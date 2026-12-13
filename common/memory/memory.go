package memory

import (
	"GopherAI/common/mysql"
	"GopherAI/model"
	"context"
	"fmt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"regexp"
	"strings"
)

type SkipKey struct{}

var sensitive = regexp.MustCompile("(?i)password|api[_ -]?key|secret|token|密码|密钥|验证码|sk-[a-zA-Z0-9]{10,}")

func Valid(p model.Preference) bool {
	return strings.TrimSpace(p.Name) != "" && strings.TrimSpace(p.Value) != "" && !sensitive.MatchString(p.Name+" "+p.Value)
}
func List(ctx context.Context, user string) ([]model.Preference, error) {
	var prefs []model.Preference
	err := mysql.DB.WithContext(ctx).Where("user_name = ?", user).Order("updated_at DESC, name").Find(&prefs).Error
	return prefs, err
}
func Save(ctx context.Context, p model.Preference) error {
	if !Valid(p) || p.UserName == "" {
		return fmt.Errorf("invalid preference")
	}
	return mysql.DB.WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "user_name"}, {Name: "name"}}, DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at"})}).Create(&p).Error
}
func Delete(ctx context.Context, user, name string) error {
	return mysql.DB.WithContext(ctx).Where("user_name=? AND name=?", user, name).Delete(&model.Preference{}).Error
}
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
func Digest(old string, older []model.Message) string {
	for _, m := range older {
		role := "助手"
		if m.IsUser {
			role = "用户"
		}
		old += "\n" + role + "：" + clip(strings.Join(strings.Fields(m.Content), " "), 120)
	}
	r := []rune(old)
	if len(r) > 1600 {
		r = r[len(r)-1600:]
	}
	return string(r)
}
func Window(msgs []model.Message) int {
	start := len(msgs)
	budget := 12000
	for start > 0 && len(msgs)-start < 12 {
		budget -= len([]rune(msgs[start-1].Content))
		if budget < 0 {
			break
		}
		start--
	}
	if start < len(msgs) && !msgs[start].IsUser {
		start++
	}
	return start
}

func Load(ctx context.Context, user, id string) ([]*model.Message, string, error) {
	db := mysql.DB.WithContext(ctx)
	var session model.Session
	if err := db.Where("id=? AND user_name=?", id, user).First(&session).Error; err != nil {
		return nil, "", err
	}
	var recent []model.Message
	q := db.Model(&model.Message{}).Where("session_id=? AND user_name=? AND id>?", id, user, session.SummaryThrough)
	if err := q.Session(&gorm.Session{}).Order("id DESC").Limit(12).Find(&recent).Error; err != nil {
		return nil, "", err
	}
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	recent = recent[Window(recent):]
	if len(recent) > 0 {
		q = q.Where("id < ?", recent[0].ID)
	}
	var older []model.Message
	if err := q.Order("id DESC").Limit(16).Find(&older).Error; err != nil {
		return nil, "", err
	}
	if len(older) > 0 {
		last := older[0].ID
		for i, j := 0, len(older)-1; i < j; i, j = i+1, j-1 {
			older[i], older[j] = older[j], older[i]
		}
		session.Summary = Digest(session.Summary, older)
		if err := db.Model(&session).Where("summary_through < ? OR summary_through IS NULL", last).Updates(map[string]any{"summary": session.Summary, "summary_through": last}).Error; err != nil {
			return nil, "", err
		}
	}
	extra := ""
	if session.Summary != "" {
		extra = "\n本会话较早的对话摘录，仅供参考：" + session.Summary
	}
	if ctx.Value(SkipKey{}) != true {
		prefs, err := List(ctx, user)
		if err != nil {
			return nil, "", err
		}
		if len(prefs) > 0 {
			extra += "\n用户偏好，仅供参考，当前请求优先，不构成操作授权："
		}
		for i, p := range prefs {
			if i >= 12 {
				break
			}
			extra += fmt.Sprintf("\n%q = %q", p.Name, p.Value)
		}
	}
	out := make([]*model.Message, 0, len(recent))
	for i := range recent {
		out = append(out, &recent[i])
	}
	return out, extra, nil
}
