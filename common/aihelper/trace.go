package aihelper

import (
	"context"
	"encoding/json"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/google/uuid"
	"sync"
	"time"
)

// ToolInvocation records one tool execution requested by the agent.
type ToolInvocation struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	ErrorCode  string `json:"error_code,omitempty"`
	Name       string `json:"name"`
	Arguments  string `json:"arguments"`
}

type toolTraceContextKey struct{}

// ToolTrace is a concurrency-safe per-request tool execution trace.
type ToolTrace struct {
	mu                                  sync.Mutex
	writeMu                             sync.Mutex
	stopped                             bool
	Route                               string
	InputTokens, OutputTokens, Requests int
	MissingUsage                        bool
	calls                               []ToolInvocation
}

// WithToolTrace enables tool execution tracing for model calls made with ctx.
func WithToolTrace(ctx context.Context) (context.Context, *ToolTrace) {
	trace := &ToolTrace{}
	return context.WithValue(ctx, toolTraceContextKey{}, trace), trace
}

func toolTraceFromContext(ctx context.Context) *ToolTrace {
	trace, _ := ctx.Value(toolTraceContextKey{}).(*ToolTrace)
	return trace
}

func (t *ToolTrace) record(name, arguments string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.calls = append(t.calls, ToolInvocation{Name: name, Arguments: arguments})
	t.mu.Unlock()
}

// Calls returns a stable snapshot of all observed tool executions.
func (t *ToolTrace) Calls() []ToolInvocation {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]ToolInvocation, len(t.calls))
	copy(out, t.calls)
	return out
}

// RecordToolInvocation lets custom AIModel implementations participate in evaluation tracing.
func RecordToolInvocation(ctx context.Context, name, arguments string) {
	toolTraceFromContext(ctx).record(name, arguments)
}

type ModeKey struct{}
type EvalKey struct{}

func (t *ToolTrace) request(in, out int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Requests++
	t.InputTokens += in
	t.OutputTokens += out
	if in+out == 0 {
		t.MissingUsage = true
	}
}
func (t *ToolTrace) start(id, name, args string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, c := range t.calls {
		if c.Status == "" && c.Name == name && c.Arguments == args && (id == "" || c.ID == id) {
			if t.calls[i].ID == "" {
				t.calls[i].ID = uuid.NewString()
			}
			t.calls[i].Status = "running"
			return i
		}
	}
	if id == "" {
		id = uuid.NewString()
	}
	t.calls = append(t.calls, ToolInvocation{ID: id, Name: name, Arguments: args, Status: "running"})
	return len(t.calls) - 1
}

type monitoredTool struct {
	tool.InvokableTool
	name string
}

func (m monitoredTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	t := toolTraceFromContext(ctx)
	if t == nil {
		return m.InvokableTool.InvokableRun(ctx, args, opts...)
	}
	i := t.start(compose.GetToolCallID(ctx), m.name, args)
	start := time.Now()
	run := func() (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return m.InvokableTool.InvokableRun(ctx, args, opts...)
	}
	var out string
	var err error
	if isMutation(m.name) {
		t.writeMu.Lock()
		defer t.writeMu.Unlock()
		if t.stopped {
			out = toolNoRetry("已有文件操作失败，已停止后续写入")
		} else {
			out, err = journal(ctx).write(ctx, m.name, args, run)
		}
	} else {
		out, err = run()
	}
	var payload struct {
		Success  *bool
		Verified bool
	}
	_ = json.Unmarshal([]byte(out), &payload)
	code := ""
	switch {
	case err != nil:
		code = "execution_error"
	case out == "" || payload.Success != nil && !*payload.Success:
		code = "tool_rejected"
	case isMutation(m.name) && !payload.Verified:
		code = "unverified_write"
	}
	t.mu.Lock()
	c := &t.calls[i]
	c.DurationMS = time.Since(start).Milliseconds()
	c.Status = "success"
	if code != "" {
		if isMutation(m.name) {
			t.stopped = true
		}
		c.Status = "failed"
		c.ErrorCode = code
	}
	t.mu.Unlock()
	return out, err
}

func isMutation(name string) bool {
	return name == "edit_file" || name == "create_file" || name == "rename_file"
}
func failedWrite(calls []ToolInvocation) bool {
	for _, c := range calls {
		if isMutation(c.Name) && c.Status != "success" {
			return true
		}
	}
	return false
}

func (t *ToolTrace) Usage() (int, int, int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.Requests, t.InputTokens, t.OutputTokens, t.MissingUsage
}
