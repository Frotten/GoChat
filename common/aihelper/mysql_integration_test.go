package aihelper

import (
	"GopherAI/common/memory"
	"GopherAI/common/mysql"
	"GopherAI/model"
	"context"
	driver "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"os"
	"strings"
	"testing"
)

// Use only a newly provisioned, disposable local test database.
func TestIsolatedMySQL(t *testing.T) {
	dsn := os.Getenv("GOAI_TEST_MYSQL")
	if dsn == "" {
		t.Skip("requires a disposable MySQL instance")
	}
	if !strings.Contains(dsn, "@tcp(127.0.0.1:") || !strings.HasSuffix(dsn, "/goai_test?parseTime=true") {
		t.Fatal("requires isolated goai_test database")
	}
	db, err := gorm.Open(driver.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	old := mysql.DB
	mysql.DB = db
	defer func() { mysql.DB = old }()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		check(db.AutoMigrate(&model.Session{}, &model.Preference{}, &model.Message{}, &model.TaskCheckpoint{}, &model.EvalRun{}, &model.EvalResult{}))
	}
	ctx := context.Background()
	for _, s := range []model.Session{{ID: "a", UserName: "alice"}, {ID: "b", UserName: "bob"}, {ID: "c", UserName: "alice"}} {
		check(db.Create(&s).Error)
	}
	for i := 0; i < 18; i++ {
		check(db.Create(&model.Message{SessionID: "a", UserName: "alice", Content: "hello", IsUser: i%2 == 0}).Error)
	}
	for _, v := range []string{"Go", "Python"} {
		check(memory.Save(ctx, model.Preference{UserName: "alice", Name: "lang", Value: v}))
	}
	msgs, extra, err := memory.Load(ctx, "alice", "a")
	check(err)
	if len(msgs) != 12 || strings.Count(extra, "hello") != 6 || !strings.Contains(extra, "Python") {
		t.Fatal(len(msgs), extra)
	}
	_, extra, err = memory.Load(ctx, "alice", "a")
	check(err)
	if strings.Count(extra, "hello") != 6 {
		t.Fatal("duplicate summary")
	}
	_, extra, err = memory.Load(ctx, "alice", "c")
	check(err)
	if !strings.Contains(extra, "Python") {
		t.Fatal("lost preference")
	}
	_, extra, err = memory.Load(ctx, "bob", "b")
	check(err)
	if extra != "" {
		t.Fatal("cross-user leak")
	}
	if _, _, err = memory.Load(ctx, "bob", "a"); err == nil {
		t.Fatal("ownership")
	}
	check(memory.Delete(ctx, "alice", "lang"))
	_, extra, err = memory.Load(ctx, "alice", "c")
	check(err)
	if extra != "" {
		t.Fatal("preference still injected")
	}
	j := journal(withTasks(ctx, "alice", "a"))
	_, err = j.start(ctx, false)
	check(err)
	state := &TaskState{Goal: "test", Plan: []TaskStep{{ID: 1}}, MaxRound: 3}
	check(j.save(ctx, "running", state))
	state.NeedUserInput = true
	check(j.save(ctx, "waiting", state))
	j2 := journal(withTasks(ctx, "alice", "a"))
	resumed, err := j2.start(ctx, true)
	check(err)
	if resumed.Goal != "test" || resumed.NeedUserInput {
		t.Fatal(resumed)
	}
	check(j2.save(ctx, "completed", resumed))
	if j.save(ctx, "running", state) == nil {
		t.Fatal("stale update accepted")
	}
	run := model.EvalRun{ID: "run", UserName: "alice", EvalStats: model.EvalStats{Mode: "off", P95: 200}}
	check(db.Create(&run).Error)
	var persisted model.EvalRun
	check(db.First(&persisted, "id=?", "run").Error)
	if persisted.P95 != 200 || persisted.Mode != "off" {
		t.Fatal("eval stats")
	}
}
