package aihelper

import (
	"GopherAI/service/tools"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalRegistry(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha\nbeta"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := tools.WithWorkspace(context.Background(), root, "")
	cases := map[string][2]string{
		"list_directory":  {`{}`, "work/a.txt"},
		"read_file_lines": {`{"file_path":"work/a.txt","start":2,"end":2}`, "beta"},
		"file_diff":       {`{"file_path":"a.txt","content":"alpha\ncharlie"}`, ` "line":2`},
		"csv_analyze":     {`{"text":"a,b\n1,2\n3,4"}`, `"rows":2`},
		"calculator":      {`{"a":6,"op":"/","b":2}`, `"value":3`},
		"json_validate":   {`{"text":"[]"}`, `"valid":true`},
	}
	for _, item := range registry(ctx) {
		info, err := item.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if tc, ok := cases[info.Name]; ok {
			out, err := item.InvokableRun(ctx, tc[0])
			if err != nil || !strings.Contains(out, strings.TrimSpace(tc[1])) {
				t.Fatal(info.Name, out, err)
			}
			delete(cases, info.Name)
		}
	}
	if len(cases) != 0 {
		t.Fatal(cases)
	}
}
