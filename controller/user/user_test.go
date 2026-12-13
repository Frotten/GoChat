package user

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"GopherAI/common/code"
	"GopherAI/common/mysql"
	captchaDB "GopherAI/common/redis"
	"GopherAI/model"
	"GopherAI/utils"
	"GopherAI/utils/myjwt"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	driver "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func post(t *testing.T, handler gin.HandlerFunc, input any, want code.Code) string {
	t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	handler(c)
	var response struct {
		Status code.Code `json:"status_code"`
		Token  string    `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Status != want {
		t.Fatalf("got status %d, want %d", response.Status, want)
	}
	return response.Token
}

func TestRegistrationRequiresUsername(t *testing.T) {
	for _, name := range []string{"", "  ", strings.Repeat("字", 51)} {
		req := map[string]string{"email": "new@example.org", "password": "examplepw", "captcha": "123456"}
		if name != "" {
			req["username"] = name
		}
		post(t, Register, req, code.CodeInvalidParams)
	}
}

// Run only with a disposable local MySQL database. No SMTP or external Redis is used.
func TestRegisterAndLogin(t *testing.T) {
	dsn := os.Getenv("GOAI_TEST_MYSQL")
	if dsn == "" {
		t.Skip("requires a disposable goai_test database")
	}
	if !strings.Contains(dsn, "@tcp(127.0.0.1:") || !strings.HasSuffix(dsn, "/goai_test?parseTime=true") {
		t.Fatal("expected a local goai_test database")
	}
	db, err := gorm.Open(driver.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := db.AutoMigrate(&model.User{}); err != nil {
		t.Fatal(err)
	}
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	store := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: store.Addr()})
	defer client.Close()
	oldDB, oldRedis := mysql.DB, captchaDB.Rdb
	mysql.DB, captchaDB.Rdb = tx, client
	defer func() { mysql.DB, captchaDB.Rdb = oldDB, oldRedis }()
	t.Setenv("CAPTCHA_DEV_MODE", "true")
	t.Chdir(t.TempDir())
	if err := os.Mkdir("config", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("config/config.toml", []byte("[jwtConfig]\nexpire_duration=1\nkey='test-only'\n"), 0600); err != nil {
		t.Fatal(err)
	}

	const name, email, password = "小林_42", "new@example.org", "examplepw"
	post(t, HandleCaptcha, CaptchaRequest{Email: email}, code.CodeSuccess)
	key := captchaDB.GenerateCaptcha(email)
	captcha, err := store.Get(key)
	if err != nil || len(captcha) != 6 {
		t.Fatal("expected a six-digit captcha")
	}
	req := RegisterRequest{Username: "  " + name + " ", Email: email, Password: password, Captcha: "wrong"}
	post(t, Register, req, code.CodeInvalidCaptcha)
	req.Captcha = captcha
	token := post(t, Register, req, code.CodeSuccess)
	if got, ok := myjwt.ParseToken(token); !ok || got != name || store.Exists(key) {
		t.Fatal("registration did not preserve username or consume captcha")
	}
	req.Email = "other@example.org"
	post(t, Register, req, code.CodeUserExist)
	req.Username, req.Email = "other", email
	post(t, Register, req, code.CodeEmailExist)
	post(t, Login, LoginRequest{Username: name, Password: "incorrect"}, code.CodeInvalidPassword)
	legacy := model.User{Username: "01234567890", Email: "old@example.org", Password: utils.MD5(password)}
	if err := tx.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	for _, username := range []string{name, legacy.Username} {
		token = post(t, Login, LoginRequest{Username: username, Password: password}, code.CodeSuccess)
		if got, ok := myjwt.ParseToken(token); !ok || got != username {
			t.Fatalf("login did not preserve username %q", username)
		}
	}
}
