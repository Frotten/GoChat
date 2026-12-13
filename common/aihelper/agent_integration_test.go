package aihelper

import (
	"GopherAI/service/tools"
	"context"
	"encoding/json"
	"github.com/cloudwego/eino/schema"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// Script only the provider. Eino, callback ordering, the workspace and verification are real.
func TestLoopbackAgent(t *testing.T) {
	if os.Getenv("GOAI_TEST_LOOPBACK") != "1" {
		t.Skip("requires local HTTP")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if len(req.Messages) > 0 {
			last := req.Messages[len(req.Messages)-1].Content
			if strings.Contains(last, "路由 Agent") || strings.Contains(last, "Plan 阶段") {
				text := "ENHANCED"
				if strings.Contains(last, "Plan 阶段") {
					text = "1. edit"
				}
				io.WriteString(w, `{"id":"plan","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"`+text+`"},"finish_reason":"stop"}],"usage":{"prompt_tokens":6,"completion_tokens":4,"total_tokens":10}}`)
				return
			}
		}
		if len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == "tool" {
			io.WriteString(w, `{"id":"reply","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"已写入"},"finish_reason":"stop"}],"usage":{"prompt_tokens":6,"completion_tokens":4,"total_tokens":10}}`)
			return
		}
		io.WriteString(w, `{"id":"call","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"write-test","type":"function","function":{"name":"edit_file","arguments":"{\"file_path\":\"missing.txt\",\"content\":\"abc\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":6,"completion_tokens":4,"total_tokens":10}}`)
	}))
	defer srv.Close()
	t.Setenv("OPENAI_API_KEY", "placeholder")
	t.Setenv("OPENAI_TYPE", "openai")
	t.Setenv("OPENAI_MODEL", "fake")
	t.Setenv("OPENAI_BASE_URL", srv.URL+"/v1")
	for mode, requests := range map[string]int{"off": 2, "auto": 4, "always": 3} {
		ctx, trace := WithToolTrace(context.WithValue(context.Background(), ModeKey{}, mode))
		ctx = tools.WithWorkspace(ctx, t.TempDir(), "")
		m, err := NewModelFromEnv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := m.GenerateResponse(ctx, []*schema.Message{{Role: schema.User, Content: "edit"}})
		if err != nil {
			t.Fatal(err)
		}
		calls := trace.Calls()
		if !strings.Contains(resp.Content, "失败") || len(calls) != 1 || calls[0].ID != "write-test" || calls[0].Status != "failed" || trace.Requests != requests || trace.InputTokens != 6*requests {
			t.Fatalf("reply=%s calls=%+v requests=%d tokens=%d", resp.Content, calls, trace.Requests, trace.InputTokens)
		}
	}
}
