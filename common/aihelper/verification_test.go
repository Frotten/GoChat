package aihelper

import (
	"GopherAI/service/tools"
	"context"
	"github.com/cloudwego/eino/schema"
	"strings"
	"testing"
)

func TestFailureOverridesOptimisticReply(t *testing.T) {
	for _, mode := range []string{"off", "auto", "always"} {
		ctx, tr := WithToolTrace(context.WithValue(context.Background(), ModeKey{}, mode))
		base := &fakeAIModel{generate: func(ctx context.Context, m []*schema.Message) (*schema.Message, error) {
			last := latestUserContent(m)
			if strings.Contains(last, "路由") {
				return &schema.Message{Content: "ENHANCED"}, nil
			}
			if strings.Contains(last, "Plan 阶段") {
				return &schema.Message{Content: "1. edit"}, nil
			}
			_, _ = (monitoredTool{&EditFileTool{}, "edit_file"}).InvokableRun(ctx, "{}")
			return &schema.Message{Content: "已写入"}, nil
		}}
		layer, err := NewTaskLayerModel(ctx, base)
		if err != nil {
			t.Fatal(err)
		}
		out, err := layer.GenerateResponse(ctx, []*schema.Message{{Role: schema.User, Content: "edit"}})
		if err != nil || out.Content != writeFailure().Content || len(tr.Calls()) != 1 || tr.Calls()[0].Status != "failed" {
			t.Fatal(mode, out, err, tr.Calls())
		}
	}
}

func TestDirectStreamKeepsChunks(t *testing.T) {
	ctx := context.WithValue(context.Background(), ModeKey{}, "off")
	b := &fakeAIModel{stream: func(ctx context.Context, msgs []*schema.Message, cb StreamCallback) (string, error) {
		cb("a\n")
		cb("  b")
		return "a\n  b", nil
	}}
	wf, err := NewWorkflowAgentModel(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := NewTaskLayerModel(ctx, wf)
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	got, err := layer.StreamResponse(ctx, []*schema.Message{{Role: schema.User, Content: "test"}}, func(s string) { parts = append(parts, s) })
	if err != nil || got != "a\n  b" || len(parts) != 2 {
		t.Fatal(err, got, parts)
	}
}

func TestMissingContentCannotOverwrite(t *testing.T) {
	ctx, _ := WithToolTrace(context.Background())
	ctx = tools.WithWorkspace(ctx, t.TempDir(), "")
	w := tools.Files(ctx)
	_, _ = w.CreateFile("draft.txt")
	_, _ = w.EditFile("draft.txt", "keep")
	edit := monitoredTool{&EditFileTool{}, "edit_file"}
	for _, args := range []string{`{"file_path":"draft.txt"}`, `{"file_path":"draft.txt","content":"again"}`} {
		out, _ := edit.InvokableRun(ctx, args)
		if !strings.Contains(out, `"success":false`) {
			t.Fatal(out)
		}
	}
	result, _ := w.ReadFile("draft.txt")
	if !strings.Contains(result, "keep") {
		t.Fatal(result)
	}
}

func TestTypedPlan(t *testing.T) {
	if got := parsePlanSteps(`{"steps":["分析","验证"]}`); len(got) != 2 || got[1].ID != 2 {
		t.Fatal(got)
	}
	for _, bad := range []string{"说明文字", `{"steps":[""]}`, `{"steps":["a"}`} {
		if len(parsePlanSteps(bad)) != 0 {
			t.Fatal(bad)
		}
	}
}
