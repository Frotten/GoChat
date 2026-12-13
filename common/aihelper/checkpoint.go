package aihelper

import (
	"GopherAI/common/mysql"
	"GopherAI/model"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"strings"
	"sync"
)

var errNoTask = errors.New("没有可恢复的任务")
var errUnknownWrite = errors.New("上次写入结果未知，请核对文件后启动新任务")

type checkpointKey struct{}
type taskStore interface {
	Load(context.Context) (model.TaskCheckpoint, error)
	Save(context.Context, model.TaskCheckpoint) error
}
type sqlTasks struct{ user, session string }

func (s sqlTasks) Load(ctx context.Context) (model.TaskCheckpoint, error) {
	var row model.TaskCheckpoint
	err := mysql.DB.WithContext(ctx).Where("session_id=? AND user_name=?", s.session, s.user).First(&row).Error
	return row, err
}
func (s sqlTasks) Save(ctx context.Context, row model.TaskCheckpoint) error {
	row.SessionID = s.session
	row.UserName = s.user
	db := mysql.DB.WithContext(ctx)
	if row.Revision == 0 {
		row.Revision = 1
		return db.Create(&row).Error
	}
	prev := row.Revision
	row.Revision++
	result := db.Model(&model.TaskCheckpoint{}).Where("session_id=? AND user_name=? AND revision=?", s.session, s.user, prev).Updates(&row)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("任务已被其他请求更新")
	}
	return nil
}
func DeleteTask(ctx context.Context, id, user string) error {
	return mysql.DB.WithContext(ctx).Where("session_id=? AND user_name=?", id, user).Delete(&model.TaskCheckpoint{}).Error
}

type taskJournal struct {
	mu      sync.Mutex
	store   taskStore
	row     model.TaskCheckpoint
	actions map[string]bool
}

func (j *taskJournal) save(ctx context.Context, status string, state *TaskState) error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if state != nil {
		b, err := json.Marshal(state)
		if err != nil {
			return err
		}
		j.row.State = string(b)
	}
	return j.flush(ctx, status)
}
func (j *taskJournal) flush(ctx context.Context, status string) error {
	b, _ := json.Marshal(j.actions)
	j.row.Actions = string(b)
	j.row.Status = status
	if err := j.store.Save(ctx, j.row); err != nil {
		return err
	}
	j.row.Revision++
	return nil
}
func journal(ctx context.Context) *taskJournal {
	j, _ := ctx.Value(checkpointKey{}).(*taskJournal)
	return j
}
func withTasks(ctx context.Context, user, id string) context.Context {
	return context.WithValue(ctx, checkpointKey{}, &taskJournal{store: sqlTasks{user, id}})
}
func (j *taskJournal) start(ctx context.Context, resume bool) (*TaskState, error) {
	if j == nil {
		return nil, nil
	}
	row, err := j.store.Load(ctx)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	j.actions = map[string]bool{}
	if !resume {
		j.row = model.TaskCheckpoint{Revision: row.Revision, TaskID: uuid.NewString()}
		return nil, nil
	}
	if row.Status == "writing" {
		return nil, errUnknownWrite
	}
	if row.Status != "running" && row.Status != "waiting" {
		return nil, errNoTask
	}
	var state TaskState
	if json.Unmarshal([]byte(row.State), &state) != nil || json.Unmarshal([]byte(row.Actions), &j.actions) != nil || j.actions == nil || state.CurrentStep < 0 || state.CurrentStep > len(state.Plan) {
		return nil, errors.New("任务存档不可用")
	}
	if state.NeedUserInput {
		state.Done = false
		state.NeedUserInput = false
		state.FinalAnswer = ""
		if state.Round > 0 {
			state.Round--
		}
	}
	j.row = row
	return &state, nil
}

// A pending reservation survives a crash between the filesystem and the database.
func (j *taskJournal) write(ctx context.Context, name, args string, run func() (string, error)) (string, error) {
	if j == nil || j.row.TaskID == "" {
		return run()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	var obj map[string]any
	if json.Unmarshal([]byte(args), &obj) != nil {
		return toolNoRetry("参数无效"), nil
	}
	for _, field := range []string{"file_path", "old_path"} {
		if path, ok := obj[field].(string); ok {
			obj[field] = strings.TrimPrefix(strings.ReplaceAll(path, "\\", "/"), "work/")
		}
	}
	data, _ := json.Marshal(obj)
	key := fmt.Sprintf("%x", sha256.Sum256(append([]byte(name), data...)))
	if j.row.Status == "writing" || j.actions[key] {
		return toolNoRetry("重复或未核实的写入已阻止"), nil
	}
	j.actions[key] = true
	if err := j.flush(ctx, "writing"); err != nil {
		return "", err
	}
	out, err := run()
	if err != nil {
		return out, err
	}
	if err = j.flush(ctx, "running"); err != nil {
		return "", err
	}
	return out, nil
}
