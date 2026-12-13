package user

import (
	"GopherAI/common/code"
	myemail "GopherAI/common/email"
	myredis "GopherAI/common/redis"
	"GopherAI/dao/user"
	"GopherAI/utils"
	"GopherAI/utils/myjwt"
	"errors"
	"log"
	"os"
	"strings"
	"unicode/utf8"
)

func Login(username, password string) (string, code.Code) {
	userInformation, err := user.ByUsername(strings.TrimSpace(username))
	if err != nil {
		return "", code.CodeServerBusy
	}
	if userInformation == nil {
		return "", code.CodeUserNotExist
	}
	if userInformation.Password != utils.MD5(password) {
		return "", code.CodeInvalidPassword
	}
	token, err := myjwt.GenerateToken(userInformation.ID, userInformation.Username)
	if err != nil {
		return "", code.CodeServerBusy
	}
	return token, code.CodeSuccess
}

func Register(username, email, password, captcha string) (string, code.Code) {
	username = strings.TrimSpace(username)
	if username == "" || utf8.RuneCountInString(username) > 50 {
		return "", code.CodeInvalidParams
	}
	existing, err := user.ByUsername(username)
	if err != nil {
		return "", code.CodeServerBusy
	}
	if existing != nil {
		return "", code.CodeUserExist
	}
	used, err := user.EmailExists(email)
	if err != nil {
		return "", code.CodeServerBusy
	}
	if used {
		return "", code.CodeEmailExist
	}
	ok, err := myredis.CheckCaptchaForEmail(email, captcha)
	if err != nil {
		return "", code.CodeServerBusy
	}
	if !ok {
		return "", code.CodeInvalidCaptcha
	}
	userInformation, err := user.Register(username, email, password)
	if errors.Is(err, user.ErrUsernameTaken) {
		return "", code.CodeUserExist
	}
	if err != nil {
		return "", code.CodeServerBusy
	}
	token, err := myjwt.GenerateToken(userInformation.ID, userInformation.Username)
	if err != nil {
		return "", code.CodeServerBusy
	}
	return token, code.CodeSuccess
}

func CaptchaDevMode() bool {
	return strings.EqualFold(os.Getenv("CAPTCHA_DEV_MODE"), "true")
}

func SendCaptcha(email_ string) code.Code {
	sendCode := utils.GetRandomNumbers(6)
	if err := myredis.SetCaptchaForEmail(email_, sendCode); err != nil {
		log.Printf("[captcha] Redis 写入失败: %v", err)
		return code.CodeServerBusy
	}
	if CaptchaDevMode() {
		log.Printf("[captcha] DEV 模式 邮箱=%s 验证码=%s（2分钟内有效）", email_, sendCode)
		return code.CodeSuccess
	}
	if err := myemail.SendCaptcha(email_, sendCode, myemail.CodeMsg); err != nil { //线上发送
		log.Printf("[captcha] 邮件发送失败: %v", err)
		return code.CodeServerBusy
	}
	return code.CodeSuccess
}
