package aihelper

import (
	"GopherAI/model"
	"context"
	"github.com/cloudwego/eino/schema"
	"gorm.io/gorm"
	"strings"
	"testing"
)

type fakeStore struct{ row model.TaskCheckpoint }

func (f *fakeStore) Load(context.Context) (model.TaskCheckpoint, error) {
	if f.row.TaskID == "" {
		return f.row, gorm.ErrRecordNotFound
	}
	return f.row, nil
}
func (f *fakeStore) Save(_ context.Context, r model.TaskCheckpoint) error {
	r.Revision++
	f.row = r
	return nil
}
func TestResumeAcrossInstances(t *testing.T) {
	store := &fakeStore{}
	planning, first, next := 0, 0, 0
	base := &fakeAIModel{generate: func(ctx context.Context, msgs []*schema.Message) (*schema.Message, error) {
		last := latestUserContent(msgs)
		out := "完成"
		switch {
		case strings.Contains(last, "Plan 阶段"):
			planning++
			out = "1. 保存记录\n2. 核对信息"
		case strings.Contains(last, "当前步骤：保存记录"):
			first++
			out = "已保存"
		case strings.Contains(last, "当前步骤：核对信息"):
			next++
			if next == 1 {
				out = "请提供标题"
			}
		}
		return &schema.Message{Role: schema.Assistant, Content: out}, nil
	}}
	for i, q := range []string{"处理记录", "/继续 Go"} {
		ctx := context.WithValue(context.Background(), checkpointKey{}, &taskJournal{store: store})
		ctx = context.WithValue(ctx, ModeKey{}, "always")
		m, err := NewTaskLayerModel(ctx, base)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := m.GenerateResponse(ctx, []*schema.Message{{Role: schema.User, Content: q}})
		if err != nil || i == 0 && store.row.Status != "waiting" || i == 1 && store.row.Status != "completed" {
			t.Fatal(i, err, resp, store.row)
		}
	}
	if planning != 1 || first != 1 || next != 2 {
		t.Fatal(planning, first, next)
	}
}
func TestJournalRejectsReplay(t *testing.T) {
	ctx := context.Background()
	store := &fakeStore{}
	j := &taskJournal{store: store}
	_, _ = j.start(ctx, false)
	if err := j.save(ctx, "running", &TaskState{}); err != nil {
		t.Fatal(err)
	}
	count := 0
	run := func() (string, error) { count++; return "ok", nil }
	if _, err := j.write(ctx, "edit_file", `{"file_path":"work/test.txt","content":"A"}`, run); err != nil {
		t.Fatal(err)
	}
	j = &taskJournal{store: store}
	if _, err := j.start(ctx, true); err != nil {
		t.Fatal(err)
	}
	_, _ = j.write(ctx, "edit_file", `{"content":"A","file_path":"test.txt"}`, run)
	if count != 1 {
		t.Fatal("replayed operation")
	}
	store.row.Status = "writing"
	if _, err := j.start(ctx, true); err == nil {
		t.Fatal("uncertain write was resumed")
	}
}
