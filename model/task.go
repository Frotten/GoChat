package model

import "time"

// One resumable enhanced task per session. Revision guards concurrent resumes.
type TaskCheckpoint struct {
	SessionID string `gorm:"primaryKey;type:varchar(36)"`
	UserName  string `gorm:"index;type:varchar(50)"`
	TaskID    string `gorm:"type:varchar(36)"`
	Revision  uint64
	Status    string `gorm:"type:varchar(16)"`
	State     string `gorm:"type:longtext"`
	Actions   string `gorm:"type:longtext"`
	UpdatedAt time.Time
}
