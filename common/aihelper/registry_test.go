package aihelper

import (
	"context"
	"encoding/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCatalogPolicy(t *testing.T) {
	cfg := remoteConfig{"docs", "https://example.org/mcp", []string{"alice"}, []string{"lookup"}, true}
	if cfg.allowed("bob") || !cfg.allowed("alice") {
		t.Fatal("user scope")
	}
	cfg.Tools = nil
	if cfg.allowed("alice") {
		t.Fatal("empty allow list")
	}
}
func TestCatalogIsolation(t *testing.T) {
	if os.Getenv("GOAI_TEST_LOOPBACK") != "1" {
		t.Skip("set GOAI_TEST_LOOPBACK=1 for the local MCP integration test")
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	for _, name := range []string{"lookup", "write"} {
		srv.AddTool(&mcp.Tool{Name: name, Description: "docs", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: name == "lookup"}, InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "fixture"}}}, nil
		})
	}
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()
	path := filepath.Join(t.TempDir(), "tools.json")
	t.Setenv("GOAI_MCP_CONFIG", path)
	cfg := remoteConfig{"docs", ts.URL, []string{"alice"}, []string{"lookup", "write"}, true}
	data, _ := json.Marshal([]remoteConfig{cfg})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), userKey{}, "alice")
	if cfg.allowed("bob") {
		t.Fatal("unauthorized")
	}
	list, closeAll := discover(ctx, "alice")
	defer closeAll()
	if len(list) != 1 {
		t.Fatal(len(list))
	}
	got, err := list[0].InvokableRun(ctx, "{}")
	if err != nil || !strings.Contains(got, "fixture") {
		t.Fatal(err, got)
	}
	t.Setenv("GOAI_MCP_CONFIG", "")
	got, _ = list[0].InvokableRun(ctx, "{}")
	if strings.Contains(got, "fixture") {
		t.Fatal("stale access")
	}
}
