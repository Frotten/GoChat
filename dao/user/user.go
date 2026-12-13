package user

import (
	"GopherAI/common/mysql"
	"GopherAI/model"
	"GopherAI/utils"
	"errors"

	driver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

var ErrUsernameTaken = errors.New("username already taken")

func ByUsername(username string) (*model.User, error) {
	user, err := mysql.GetUserByUsername(username)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return user, err
}

func EmailExists(email string) (bool, error) {
	var count int64
	err := mysql.DB.Model(&model.User{}).Where("email = ?", email).Count(&count).Error
	return count > 0, err
}

func Register(username, email, password string) (*model.User, error) {
	user, err := mysql.InsertUser(&model.User{
		Email:    email,
		Name:     username,
		Username: username,
		Password: utils.MD5(password),
	})
	var duplicate *driver.MySQLError
	if errors.As(err, &duplicate) && duplicate.Number == 1062 {
		return nil, ErrUsernameTaken
	}
	return user, err
}
