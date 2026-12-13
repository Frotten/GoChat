package model

import "time"

type Preference struct {
	UserName  string    `gorm:"primaryKey;type:varchar(50)" json:"-"`
	Name      string    `gorm:"primaryKey;type:varchar(48)" json:"name" binding:"required,max=48"`
	Value     string    `gorm:"type:varchar(320)" json:"value" binding:"required,max=320"`
	UpdatedAt time.Time `json:"updated_at"`
}
