package aihelper

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/cloudwego/eino-ext/components/model/ark"
	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/flow/agent"
	"github.com/cloudwego/eino/flow/agent/react"
	"github.com/cloudwego/eino/schema"
)

type StreamCallback func(msg string)

// AIModel 定义AI模型接口
type AIModel interface {
	GenerateResponse(ctx context.Context, messages []*schema.Message) (*schema.Message, error)
	StreamResponse(ctx context.Context, messages []*schema.Message, cb StreamCallback) (string, error)
	GetModelType() string
}

// AgentModel 统一的 Eino ReAct Agent 封装，底层可为 OpenAI 兼容 API 或火山方舟。
type AgentModel struct {
	llm       react.Agent
	modelType string
}

func openAIType() string {
	return strings.ToLower(strings.TrimSpace(os.Getenv("OPENAI_TYPE")))
}

func newChatModel(ctx context.Context) (model.ToolCallingChatModel, string, error) {
	return namedModel(ctx, "")
}
func namedModel(ctx context.Context, name string) (model.ToolCallingChatModel, string, error) {
	switch openAIType() {
	case "ark":
		if name == "" {
			name = os.Getenv("OPENAI_MODEL")
		}
		llm, err := ark.NewChatModel(ctx, &ark.ChatModelConfig{
			APIKey:  os.Getenv("OPENAI_API_KEY"),
			Model:   name,
			BaseURL: os.Getenv("OPENAI_BASE_URL"),
		})
		return llm, "ark", err
	default:
		cfg := openaiCompatibleConfig()
		if name != "" {
			cfg.Model = name
		}
		llm, err := openai.NewChatModel(ctx, cfg)
		return llm, resolveModelType(), err
	}
}

// openaiCompatibleConfig 构建 OpenAI 兼容客户端配置。
// Ollama 通过 /v1 端点接入；DeepSeek 等思考模式模型默认关闭 thinking 以保证 ReAct 工具链可用。
func openaiCompatibleConfig() *openai.ChatModelConfig {
	if openAIType() == "ollama" {
		baseURL := os.Getenv("OLLAMA_BASE_URL")
		if baseURL == "" {
			baseURL = "http://localhost:11434"
		}
		return &openai.ChatModelConfig{
			BaseURL: strings.TrimRight(baseURL, "/") + "/v1",
			APIKey:  "ollama",
			Model:   os.Getenv("OLLAMA_MODEL"),
		}
	}

	baseURL := os.Getenv("OPENAI_BASE_URL")
	cfg := &openai.ChatModelConfig{
		APIKey:  os.Getenv("OPENAI_API_KEY"),
		Model:   os.Getenv("OPENAI_MODEL"),
		BaseURL: baseURL,
		ByAzure: os.Getenv("OPENAI_BY_AZURE") == "true",
	}
	if shouldDisableThinking(baseURL) {
		cfg.ExtraFields = map[string]any{
			"thinking": map[string]string{"type": "disabled"},
		}
	}
	return cfg
}

func resolveModelType() string {
	switch openAIType() {
	case "ollama":
		return "ollama"
	case "ark":
		return "ark"
	default:
		return "openai"
	}
}

func shouldDisableThinking(baseURL string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OPENAI_THINKING"))) {
	case "enabled":
		return false
	case "disabled":
		return true
	}
	return strings.Contains(strings.ToLower(baseURL), "deepseek.com")
}

func llmToAgent(ctx context.Context, llm model.ToolCallingChatModel) (*react.Agent, error) {
	var registered []tool.BaseTool
	seen := map[string]bool{}
	for _, item := range registry(ctx) {
		info, err := item.Info(ctx)
		if err != nil {
			return nil, err
		}
		if seen[info.Name] {
			return nil, fmt.Errorf("duplicate tool %s", info.Name)
		}
		seen[info.Name] = true
		registered = append(registered, monitoredTool{item, info.Name})
	}
	agent, err := react.NewAgent(ctx, &react.AgentConfig{
		ToolCallingModel: llm,
		ToolsConfig: compose.ToolsNodeConfig{
			Tools: registered,
		},
		MaxStep: 10,
	})
	if err != nil {
		return nil, fmt.Errorf("create agent failed: %w", err)
	}
	return agent, nil
}

func NewAgentModel(ctx context.Context) (*AgentModel, error) {
	llm, modelType, err := newChatModel(ctx)
	if err != nil {
		return nil, fmt.Errorf("create chat model failed: %w", err)
	}
	agent, err := llmToAgent(ctx, llm)
	if err != nil {
		return nil, err
	}
	return &AgentModel{llm: *agent, modelType: modelType}, nil
}

func (m *AgentModel) GenerateResponse(ctx context.Context, messages []*schema.Message) (*schema.Message, error) {
	var opts []agent.AgentOption
	if handler := toolTraceCallback(ctx); handler != nil {
		opts = append(opts, agent.WithComposeOptions(compose.WithCallbacks(handler)))
	}
	resp, err := m.llm.Generate(ctx, messages, opts...)
	if err != nil {
		return nil, fmt.Errorf("%s generate failed: %w", m.modelType, err)
	}
	return resp, nil
}

func toolTraceCallback(ctx context.Context) callbacks.Handler {
	trace := toolTraceFromContext(ctx)
	if trace == nil {
		return nil
	}
	return callbacks.NewHandlerBuilder().OnStartFn(
		func(ctx context.Context, info *callbacks.RunInfo, input callbacks.CallbackInput) context.Context {
			if info == nil || info.Component != compose.ComponentOfToolsNode {
				return ctx
			}
			message, ok := input.(*schema.Message)
			if !ok || message == nil {
				return ctx
			}
			for _, call := range message.ToolCalls {
				trace.mu.Lock()
				trace.calls = append(trace.calls, ToolInvocation{ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments})
				trace.mu.Unlock()
			}
			return ctx
		},
	).OnEndFn(func(ctx context.Context, info *callbacks.RunInfo, out callbacks.CallbackOutput) context.Context {
		if info != nil && info.Component == components.ComponentOfChatModel {
			v := model.ConvCallbackOutput(out)
			if v != nil && v.TokenUsage != nil {
				trace.request(v.TokenUsage.PromptTokens, v.TokenUsage.CompletionTokens)
			} else {
				trace.request(0, 0)
			}
		}
		return ctx
	}).Build()
}

func (m *AgentModel) StreamResponse(ctx context.Context, messages []*schema.Message, cb StreamCallback) (string, error) {
	stream, err := m.llm.Stream(ctx, messages)
	if err != nil {
		return "", fmt.Errorf("%s stream failed: %w", m.modelType, err)
	}
	defer stream.Close()

	var fullResp strings.Builder
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("%s stream recv failed: %w", m.modelType, err)
		}
		if len(msg.Content) > 0 {
			fullResp.WriteString(msg.Content)
			cb(msg.Content)
		}
	}
	return fullResp.String(), nil
}

func (m *AgentModel) GetModelType() string {
	return m.modelType
}

type controlModel struct {
	AIModel
	plain model.BaseChatModel
}

func (c *controlModel) GenerateResponse(ctx context.Context, msgs []*schema.Message) (*schema.Message, error) {
	res, err := c.plain.Generate(ctx, msgs)
	t := toolTraceFromContext(ctx)
	if res != nil && res.ResponseMeta != nil && res.ResponseMeta.Usage != nil {
		u := res.ResponseMeta.Usage
		t.request(u.PromptTokens, u.CompletionTokens)
	} else {
		t.request(0, 0)
	}
	return res, err
}

func (c *controlModel) StreamResponse(ctx context.Context, msgs []*schema.Message, cb StreamCallback) (string, error) {
	stream, err := c.plain.Stream(ctx, msgs)
	if err != nil {
		return "", err
	}
	defer stream.Close()
	var text strings.Builder
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			return text.String(), nil
		}
		if err != nil {
			return "", err
		}
		if msg.Content != "" {
			cb(msg.Content)
			text.WriteString(msg.Content)
		}
	}
}
