package tools

import (
	"GopherAI/config"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/format"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const maxFileReadBytes = 32 * 1024

func GoFmt(code string) (string, error) {
	buf, err := format.Source([]byte(code))
	if err != nil {
		return "", err
	}
	return string(buf), nil
}

// Workspace holds the versions observed by one request, across all workflow steps.
type Workspace struct {
	Root, Info string
	versions   map[string][32]byte
}
type workspaceKey struct{}

var fileMu sync.Mutex

func WithWorkspace(ctx context.Context, root, info string) context.Context {
	return context.WithValue(ctx, workspaceKey{}, &Workspace{Root: root, Info: info, versions: make(map[string][32]byte)})
}
func WithUserWorkspace(ctx context.Context, user string) context.Context {
	cfg := config.GetConfig().FileConfig
	root := ""
	if cfg.WorkPath != "" && user != "" {
		root = filepath.Join(cfg.WorkPath, fmt.Sprintf("%x", sha256.Sum256([]byte(user))))
	}
	return WithWorkspace(ctx, root, filepath.Join(cfg.BasePath, "Info"))
}
func Files(ctx context.Context) *Workspace {
	if w, ok := ctx.Value(workspaceKey{}).(*Workspace); ok {
		return w
	}
	return &Workspace{}
}

func (w *Workspace) path(input string, writable bool) (string, error) {
	input = strings.TrimSpace(strings.ReplaceAll(input, "\\", "/"))
	root := w.Root
	if strings.HasPrefix(strings.ToLower(input), "info/") {
		if writable {
			return "", fmt.Errorf("知识库只读")
		}
		root = w.Info
		input = input[5:]
	} else if strings.HasPrefix(strings.ToLower(input), "work/") {
		input = input[5:]
	}
	if root == "" || !filepath.IsLocal(input) || strings.Contains(input, ":") {
		return "", fmt.Errorf("路径无效")
	}
	path := root
	for _, part := range strings.Split(input, "/") {
		if part == "." || part == ".." || part == "" || strings.TrimRight(part, ". ") != part {
			return "", fmt.Errorf("非法路径")
		}
		path = filepath.Join(path, part)
		st, err := os.Lstat(path)
		if err != nil && !os.IsNotExist(err) || err == nil && st.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("路径不可访问")
		}
	}
	return path, nil
}
func toolJSONResult(payload map[string]interface{}) string {
	data, err := json.Marshal(payload)
	if err != nil {
		return `{"success":false,"retry":false,"message":"结果序列化失败"}`
	}
	return string(data)
}

func toolNoRetry(message string) string {
	return toolJSONResult(map[string]interface{}{
		"success": false,
		"retry":   false,
		"message": message,
	})
}

func isSearchableTextFile(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".txt", ".md", ".json", ".yaml", ".yml", ".xml", ".csv", ".log", ".go", ".js", ".ts", ".vue", ".html", ".css":
		return true
	default:
		return ext == ""
	}
}

func (w *Workspace) SearchFile(Keyword string) (string, error) {
	keyword := strings.TrimSpace(Keyword)
	if keyword == "" {
		return toolNoRetry("keyword 不能为空"), nil
	}

	roots := []struct{ root, relBase string }{{w.Root, "work"}, {w.Info, "Info"}}
	lowerKeyword := strings.ToLower(keyword)
	type fileItem struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	matches := make([]fileItem, 0)
	seen := make(map[string]bool)

	for _, root := range roots {
		if root.root == "" {
			continue
		}
		walkErr := filepath.Walk(root.root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() {
				return nil
			}
			if !info.Mode().IsRegular() || info.Size() > 2<<20 || !isSearchableTextFile(info.Name()) {
				return nil
			}

			rel, relErr := filepath.Rel(root.root, path)
			if relErr != nil {
				return nil
			}
			displayPath := filepath.ToSlash(filepath.Join(root.relBase, rel))

			nameMatched := strings.Contains(strings.ToLower(info.Name()), lowerKeyword)
			contentMatched := false
			if !nameMatched {
				content, readErr := os.ReadFile(path)
				if readErr == nil && strings.Contains(strings.ToLower(string(content)), lowerKeyword) {
					contentMatched = true
				}
			}
			if !nameMatched && !contentMatched {
				return nil
			}
			if seen[displayPath] {
				return nil
			}
			seen[displayPath] = true
			matches = append(matches, fileItem{
				Name: info.Name(),
				Path: displayPath,
			})
			return nil
		})
		if walkErr != nil {
			return toolNoRetry(fmt.Sprintf("搜索失败: %v", walkErr)), nil
		}
	}
	if len(matches) == 0 {
		return toolJSONResult(map[string]interface{}{
			"success": true,
			"files":   []fileItem{},
			"message": fmt.Sprintf("未找到包含关键词 %q 的文件，请勿猜测文件名，可更换关键词或告知用户", keyword),
			"retry":   false,
		}), nil
	}
	return toolJSONResult(map[string]interface{}{
		"success": true,
		"files":   matches,
		"message": "请从 files 中选择一项，将其 path 原样传给 read_file 或 edit_file",
		"retry":   false,
	}), nil
}

func (w *Workspace) ReadFile(filePath string) (string, error) {
	fileMu.Lock()
	defer fileMu.Unlock()
	path, err := w.path(filePath, false)
	if err != nil {
		return toolNoRetry(fmt.Sprintf("路径无效: %v。不要重试 read_file，请重新调用 search_files 获取真实路径", err)), nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return toolNoRetry(fmt.Sprintf("文件 %q 不存在。不要重试 read_file，请重新调用 search_files 或告知用户文件不存在", filePath)), nil
		}
		return toolNoRetry(fmt.Sprintf("无法访问文件: %v。不要重试 read_file", err)), nil
	}
	if !info.Mode().IsRegular() {
		return toolNoRetry("目标是目录而非文件。不要重试 read_file，请从 search_files 结果中选择文件 path"), nil
	}
	file, err := os.Open(path)
	if err != nil {
		return toolNoRetry(fmt.Sprintf("打开文件失败: %v。不要重试 read_file", err)), nil
	}
	defer file.Close()
	limited := io.LimitReader(file, maxFileReadBytes+1)
	contentBytes, err := io.ReadAll(limited)
	if err != nil {
		return toolNoRetry(fmt.Sprintf("读取文件失败: %v。不要重试 read_file", err)), nil
	}
	truncated := len(contentBytes) > maxFileReadBytes
	if truncated {
		contentBytes = contentBytes[:maxFileReadBytes]
	}
	if !truncated {
		w.versions[path] = sha256.Sum256(contentBytes)
	} else {
		delete(w.versions, path)
	}
	content := string(contentBytes)
	if truncated {
		content += fmt.Sprintf("\n\n[内容已截断，仅返回前 %d 字节]", maxFileReadBytes)
	}
	return toolJSONResult(map[string]interface{}{
		"success": true,
		"path":    filepath.ToSlash(filePath),
		"content": content, "truncated": truncated,
	}), nil
}

func (w *Workspace) CreateFile(title string) (string, error) {
	fileMu.Lock()
	defer fileMu.Unlock()
	title = strings.TrimSpace(title)
	path, err := w.path(title, true)
	if err != nil || filepath.Base(title) != title {
		return toolNoRetry("文件名无效"), nil
	}
	if os.MkdirAll(w.Root, 0700) != nil {
		return toolNoRetry("工作目录不可用"), nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return toolNoRetry("文件已存在或无法创建"), nil
	}
	if f.Close() != nil {
		return toolNoRetry("无法确认创建结果"), nil
	}
	return w.verify(path, title, nil)
}

func (w *Workspace) verify(path, name string, want []byte) (string, error) {
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(want, got) {
		delete(w.versions, path)
		return toolNoRetry("回读校验失败，请检查实际文件"), nil
	}
	w.versions[path] = sha256.Sum256(got)
	return toolJSONResult(map[string]interface{}{"success": true, "path": filepath.ToSlash(name), "verified": true}), nil
}

func (w *Workspace) EditFile(name, content string) (string, error) {
	fileMu.Lock()
	defer fileMu.Unlock()
	path, err := w.path(name, true)
	version, ok := w.versions[path]
	if err != nil || !ok {
		return toolNoRetry("请先创建或完整读取目标文件"), nil
	}
	old, err := os.ReadFile(path)
	if err != nil || sha256.Sum256(old) != version {
		return toolNoRetry("文件已变更或无法读取，停止写入"), nil
	}
	if len(content) > maxFileReadBytes {
		return toolNoRetry("内容超过可校验的文件长度"), nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".goai-*")
	if err != nil {
		return toolNoRetry("无法创建临时文件"), nil
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(content)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return toolNoRetry("临时写入失败"), nil
	}
	current, err := os.ReadFile(path)
	if err != nil || sha256.Sum256(current) != version {
		return toolNoRetry("文件版本冲突"), nil
	}
	if os.Rename(f.Name(), path) != nil {
		return toolNoRetry("写入失败"), nil
	}
	return w.verify(path, name, []byte(content))
}

func GoFmtCode(Code string) (string, error) {
	formatted, err := GoFmt(Code)
	if err != nil {
		return toolNoRetry(fmt.Sprintf("代码格式化失败: %v。请确保只对 Go 代码使用 format_go_code 工具", err)), nil
	}
	return formatted, nil
}

func (w *Workspace) RenameFile(oldName, title string) (string, error) {
	fileMu.Lock()
	defer fileMu.Unlock()
	old, err := w.path(oldName, true)
	if err != nil {
		return toolNoRetry("源路径无效"), nil
	}
	dst, err := w.path(title, true)
	if err != nil || filepath.Base(title) != title {
		return toolNoRetry("目标文件名无效"), nil
	}
	st, err := os.Stat(old)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxFileReadBytes {
		return toolNoRetry("源文件不可用"), nil
	}
	data, err := os.ReadFile(old)
	if err != nil {
		return toolNoRetry("源文件读取失败"), nil
	}
	if ver, ok := w.versions[old]; ok && sha256.Sum256(data) != ver {
		return toolNoRetry("源文件版本冲突"), nil
	}
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		return toolNoRetry("目标文件已存在"), nil
	}
	if os.Rename(old, dst) != nil {
		return toolNoRetry("重命名失败"), nil
	}
	delete(w.versions, old)
	return w.verify(dst, title, data)
}

func (w *Workspace) List() (string, error) {
	if w.Root == "" {
		return toolNoRetry("工作目录不可用"), nil
	}
	entries, err := os.ReadDir(w.Root)
	if err != nil && !os.IsNotExist(err) {
		return toolNoRetry("无法列出目录"), nil
	}
	files := []string{}
	for _, e := range entries {
		if len(files) >= 100 {
			break
		}
		if e.Type().IsRegular() && !strings.HasPrefix(e.Name(), ".goai-") {
			files = append(files, "work/"+e.Name())
		}
	}
	return toolJSONResult(map[string]any{"success": true, "files": files}), nil
}
func (w *Workspace) Lines(name string, start, end int) (string, error) {
	if start < 1 || end < start || end-start >= 200 {
		return toolNoRetry("行范围无效"), nil
	}
	path, err := w.path(name, false)
	if err != nil {
		return toolNoRetry("路径无效"), nil
	}
	f, err := os.Open(path)
	if err != nil {
		return toolNoRetry("无法读取文件"), nil
	}
	defer f.Close()
	r := bufio.NewScanner(io.LimitReader(f, 2<<20))
	var lines []string
	size := 0
	for n := 1; n <= end && r.Scan(); n++ {
		if n < start {
			continue
		}
		size += len(r.Bytes())
		if size > maxFileReadBytes {
			return toolNoRetry("选中内容过长"), nil
		}
		lines = append(lines, r.Text())
	}
	if r.Err() != nil || len(lines) == 0 {
		return toolNoRetry("无法读取指定行"), nil
	}
	return toolJSONResult(map[string]any{"success": true, "lines": lines}), nil
}
func (w *Workspace) Compare(name, text string) (string, error) {
	raw, err := w.ReadFile(name)
	var data struct {
		Success, Truncated bool
		Content            string
	}
	if err != nil || json.Unmarshal([]byte(raw), &data) != nil || !data.Success || data.Truncated || len(text) > maxFileReadBytes {
		return toolNoRetry("文件不可用或过大"), nil
	}
	before, after := strings.Split(data.Content, "\n"), strings.Split(text, "\n")
	changes := []map[string]any{}
	for i := 0; i < max(len(before), len(after)); i++ {
		if i < len(before) && i < len(after) && before[i] == after[i] {
			continue
		}
		change := map[string]any{"line": i + 1}
		if i < len(before) {
			change["before"] = before[i]
		}
		if i < len(after) {
			change["after"] = after[i]
		}
		changes = append(changes, change)
		if len(changes) > 100 {
			return toolNoRetry("差异超过 100 行"), nil
		}
	}
	return toolJSONResult(map[string]any{"success": true, "equal": len(changes) == 0, "changes": changes}), nil
}
