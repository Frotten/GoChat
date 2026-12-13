package aihelper

import (
	"GopherAI/common/rag"
	"GopherAI/service/tools"
	"context"
	"encoding/csv"
	"encoding/json"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"io"
	"math"
	"strings"
)

type localFunction struct {
	name, description string
	params            map[string]schema.DataType
	run               func(context.Context, map[string]any) (string, error)
}

func (f localFunction) Info(context.Context) (*schema.ToolInfo, error) {
	params := map[string]*schema.ParameterInfo{}
	for key, kind := range f.params {
		params[key] = &schema.ParameterInfo{Type: kind, Required: true}
	}
	return &schema.ToolInfo{Name: f.name, Desc: f.description, ParamsOneOf: schema.NewParamsOneOfByParams(params)}, nil
}
func (f localFunction) InvokableRun(ctx context.Context, raw string, opts ...tool.Option) (string, error) {
	var args map[string]any
	if len(raw) > 128*1024 || json.Unmarshal([]byte(raw), &args) != nil {
		return toolNoRetry("参数格式错误"), nil
	}
	for k, kind := range f.params {
		switch kind {
		case schema.String:
			if _, ok := args[k].(string); !ok {
				return toolNoRetry("缺少文本参数 " + k), nil
			}
		case schema.Number, schema.Integer:
			n, ok := args[k].(float64)
			if !ok || kind == schema.Integer && n != math.Trunc(n) {
				return toolNoRetry("数字参数错误 " + k), nil
			}
		}
	}
	return f.run(ctx, args)
}

type params = map[string]schema.DataType

func extensions() []tool.InvokableTool {
	return []tool.InvokableTool{
		localFunction{"list_directory", "列出本人工作目录中的文件（最多 100 项）", params{}, func(ctx context.Context, _ map[string]any) (string, error) { return tools.Files(ctx).List() }},
		localFunction{"read_file_lines", "按行读取文本，start 和 end 从 1 开始，最多 200 行", params{"file_path": schema.String, "start": schema.Integer, "end": schema.Integer}, func(ctx context.Context, a map[string]any) (string, error) {
			return tools.Files(ctx).Lines(a["file_path"].(string), int(a["start"].(float64)), int(a["end"].(float64)))
		}},
		localFunction{"file_diff", "预览新内容 content 与现有文件不同的行，不写入", params{"file_path": schema.String, "content": schema.String}, func(ctx context.Context, a map[string]any) (string, error) {
			return tools.Files(ctx).Compare(a["file_path"].(string), a["content"].(string))
		}},
		localFunction{"calculator", "两个数进行四则运算，op 仅限 + - * /", params{"a": schema.Number, "b": schema.Number, "op": schema.String}, calculate},
		localFunction{"csv_analyze", "检查 CSV 文本，首行为表头，统计行数和列数", params{"text": schema.String}, analyzeCSV},
		localFunction{"search_knowledge", "按问题查找公共知识库片段和来源", params{"query": schema.String}, func(ctx context.Context, a map[string]any) (string, error) {
			hits, err := rag.GetService().RetrieveHits(ctx, a["query"].(string), 4)
			if err != nil {
				return toolNoRetry("知识库检索失败"), nil
			}
			return toolJSONResult(map[string]any{"success": true, "hits": hits}), nil
		}},
	}
}
func calculate(_ context.Context, a map[string]any) (string, error) {
	x, y := a["a"].(float64), a["b"].(float64)
	switch a["op"] {
	case "+":
		x += y
	case "-":
		x -= y
	case "*":
		x *= y
	case "/":
		if y == 0 {
			return toolNoRetry("除数不能为零"), nil
		}
		x /= y
	default:
		return toolNoRetry("未知运算符"), nil
	}
	return toolJSONResult(map[string]any{"success": true, "value": x}), nil
}
func analyzeCSV(_ context.Context, a map[string]any) (string, error) {
	r := csv.NewReader(strings.NewReader(a["text"].(string)))
	headers, err := r.Read()
	if err != nil {
		return toolNoRetry("缺少 CSV 表头"), nil
	}
	rows := 0
	for {
		_, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return toolNoRetry("CSV 行列不一致或格式无效"), nil
		}
		rows++
	}
	return toolJSONResult(map[string]any{"success": true, "rows": rows, "columns": len(headers)}), nil
}
