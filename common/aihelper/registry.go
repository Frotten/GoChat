package aihelper

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

type validateJSON struct{}

func (*validateJSON) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "json_validate", Desc: "检查 JSON 文本是否合法", ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{"text": {Type: schema.String, Required: true}})}, nil
}
func (*validateJSON) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	var a struct{ Text *string }
	if json.Unmarshal([]byte(args), &a) != nil || a.Text == nil || len(*a.Text) > 65536 {
		return toolNoRetry("请提供 64KB 内的文本"), nil
	}
	return toolJSONResult(map[string]any{"success": true, "valid": json.Valid([]byte(*a.Text))}), nil
}

type extraToolsKey struct{}
type userKey struct{}

func registry(ctx context.Context) []tool.InvokableTool {
	local := []tool.InvokableTool{
		&GetCurrentTimeTool{},
		&FormatGoCodeTool{},
		&SearchFilesTool{},
		&RenameFileTool{},
		&CreateFileTool{},
		&WebSearchTool{},
		&ReadFileTool{},
		&EditFileTool{},
		&validateJSON{},
	}
	extra, _ := ctx.Value(extraToolsKey{}).([]tool.InvokableTool)
	local = append(local, extensions()...)
	return append(local, extra...)
}

// Only operator-configured read-only services are eligible for discovery.
type remoteConfig struct {
	Name, URL    string
	Users, Tools []string
	Enabled      bool
}

func catalog() []remoteConfig {
	path := os.Getenv("GOAI_MCP_CONFIG")
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	var servers []remoteConfig
	if err != nil || json.Unmarshal(data, &servers) != nil {
		return nil
	}
	return servers
}

var safeName = regexp.MustCompile("^[A-Za-z0-9_-]{1,29}$")

func (s remoteConfig) allowed(user string) bool {
	u, err := url.Parse(s.URL)
	return err == nil && u.User == nil && u.Hostname() != "" && (u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")) && safeName.MatchString(s.Name) && s.Enabled && user != "" && slices.Contains(s.Users, user) && len(s.Tools) > 0
}

type remoteTool struct {
	server  remoteConfig
	session *mcp.ClientSession
	info    *schema.ToolInfo
	name    string
}

func (r *remoteTool) Info(context.Context) (*schema.ToolInfo, error) { return r.info, nil }
func (r *remoteTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	user, _ := ctx.Value(userKey{}).(string)
	for _, s := range catalog() {
		if s.Name != r.server.Name || s.URL != r.server.URL || !s.allowed(user) || !slices.Contains(s.Tools, r.name) || ctx.Value(EvalKey{}) == true {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(args), &obj) != nil || obj == nil {
			return toolNoRetry("参数无效"), nil
		}
		ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		result, err := r.session.CallTool(ctx, &mcp.CallToolParams{Name: r.name, Arguments: obj})
		if err != nil || result == nil || result.IsError {
			return toolNoRetry("远端工具调用失败"), nil
		}
		data, err := json.Marshal(result.Content)
		if err != nil || len(data) > 32768 {
			return toolNoRetry("远端结果过大或不可用"), nil
		}
		return toolJSONResult(map[string]any{"success": true, "data": json.RawMessage(data)}), nil
	}
	return toolNoRetry("工具已停用或未授权"), nil
}
func discover(ctx context.Context, user string) ([]tool.InvokableTool, func()) {
	var sessions []*mcp.ClientSession
	var all []tool.InvokableTool
	seen := map[string]bool{}
	timeout, cancel := context.WithTimeout(ctx, 4*time.Second)
	for _, s := range catalog() {
		if !s.allowed(user) || timeout.Err() != nil {
			continue
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "GoAI", Version: "1"}, nil)
		httpClient := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		cs, err := client.Connect(timeout, &mcp.StreamableClientTransport{Endpoint: s.URL, HTTPClient: httpClient, MaxRetries: -1}, nil)
		if err != nil {

			continue
		}
		sessions = append(sessions, cs)
		for def, err := range cs.Tools(timeout, nil) {
			if err != nil {

				break
			}

			if def.Annotations == nil || !def.Annotations.ReadOnlyHint || !safeName.MatchString(def.Name) || !slices.Contains(s.Tools, def.Name) {
				continue
			}
			name := fmt.Sprintf("mcp_%s_%s", s.Name, def.Name)
			if seen[name] {
				continue
			}
			raw, e := json.Marshal(def.InputSchema)
			var js jsonschema.Schema

			if e != nil || json.Unmarshal(raw, &js) != nil || js.Type != "object" || strings.TrimSpace(def.Description) == "" {
				continue
			}
			seen[name] = true
			info := &schema.ToolInfo{Name: name, Desc: def.Description, ParamsOneOf: schema.NewParamsOneOfByJSONSchema(&js)}
			all = append(all, &remoteTool{s, cs, info, def.Name})
		}
	}
	return all, func() {
		cancel()
		for _, cs := range sessions {
			cs.Close()
		}
	}
}

// Bind a new catalog snapshot for this turn without changing the cached local agent.
func (a *AIHelper) modelForTurn(ctx context.Context, user string) (context.Context, AIModel, func()) {
	ctx = context.WithValue(ctx, userKey{}, user)
	if selection, _ := ctx.Value(ReviewKey{}).(string); selection != "" {
		return ctx, a.model, func() {}
	}
	extra, closeAll := discover(ctx, user)
	if len(extra) > 0 {
		m, err := NewModelFromEnv(context.WithValue(ctx, extraToolsKey{}, extra))
		if err == nil {
			return ctx, m, closeAll
		}
	}
	return ctx, a.model, closeAll
}
