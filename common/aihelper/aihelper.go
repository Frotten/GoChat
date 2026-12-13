package aihelper

import (
	"GopherAI/common/memory"
	"GopherAI/common/mysql"
	"GopherAI/common/rag"
	"GopherAI/model"
	"GopherAI/service/tools"
	"GopherAI/utils"
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/cloudwego/eino/schema"
)

var promoteTemplate = `你是智能助手，用自然语言与用户对话。

【闲聊】问候、寒暄：明确知道的信息直接回答。但不要编造虚假信息。

【信息】涉及到具体信息的部分：尽量使用工具获取信息再回答，如果工具无法获取，请明确告诉用户“我不知道”，不要编造虚假信息。

【新建文件并写入内容】用户要创建/写一个带内容的新文件时：
1. 先创建空文件（只需文件名，如 note.txt，不要路径前缀）
2. 再写入内容（file_path 必须使用上一步返回的 path 原样，不要加 work/ 前缀）
3. 不要为此先搜索；新文件还不存在，搜索一定失败
4. 完成后用自然语言说明：文件名、是否成功、写入是否完成

【修改 work 目录下已有文件】仅当用户明确要改已有文件时：
1. 先搜索定位文件
2. 完整读取目标文件，再覆盖写入；path 原样使用 search_files 返回的 path（例如 work/TempT）
3. 搜不到则告知用户，不要编造路径

【读取文件】路径未知时：先搜索再读取，基于读取结果回答。

【回复风格】禁止在回复中出现 JSON、函数名、tool、parameters；代码用 markdown 代码块。

【提问】 当用户提问时：
1. 请一步一步进行分析，如果需要调用工具，请先分析问题。遇到到不确定的情况，请先分析问题，必要时调用工具。
2. 如果问题无法回答，请直接说明无法回答，不要编造答案。

【任务】 当用户明确提出任务时：
1. 先分析任务，必要时调用工具。
2. 如果任务无法完成，请直接说明无法完成，不要编造答案。
3. 完成任务后先确认是否满足用户要求，再用自然语言说明完成情况。若不满足任务，则可以尝试重新执行任务，直到满足用户要求。`

// AIHelper AI助手结构体，包含消息历史和AI模型
type AIHelper struct {
	model    AIModel
	messages []*model.Message
	mu       sync.Mutex
	extra    string
	//一个会话绑定一个AIHelper
	SessionID string
}

// NewAIHelper 创建新的AIHelper实例
func NewAIHelper(model_ AIModel, SessionID string) *AIHelper {
	return &AIHelper{
		model:     model_,
		messages:  make([]*model.Message, 0),
		SessionID: SessionID,
	}
}

func (a *AIHelper) prepare(ctx context.Context, user, question string) error {
	recent, extra, err := memory.Load(ctx, user, a.SessionID)
	if err != nil {
		return err
	}
	a.messages = recent
	a.extra = extra
	msg := &model.Message{SessionID: a.SessionID, UserName: user, Content: question, IsUser: true}
	if err = mysql.DB.WithContext(ctx).Create(msg).Error; err != nil {
		return err
	}
	a.messages = append(a.messages, msg)
	return nil
}

func (a *AIHelper) buildMessagesWithRAG(ctx context.Context, userQuestion string) []*schema.Message {

	messages := utils.ConvertToSchemaMessages(a.messages)

	query := userQuestion
	if strings.HasPrefix(query, "它") || strings.HasPrefix(query, "他") || strings.HasPrefix(query, "这个") || strings.HasPrefix(query, "那它") {
		for i := len(messages) - 2; i >= 0; i-- {
			if messages[i].Role == schema.User {
				r := []rune(messages[i].Content)
				if len(r) > 256 {
					r = r[:256]
				}
				query = string(r) + " " + query
				break
			}
		}
	}
	contextText := rag.GetService().Retrieve(ctx, query)
	return append([]*schema.Message{BuildSystemPrompt(contextText + a.extra)}, messages...)
}

// BuildSystemPrompt keeps production and evaluation requests on the same prompt path.
func BuildSystemPrompt(contextText string) *schema.Message {
	content := promoteTemplate
	if strings.TrimSpace(contextText) != "" {
		content = fmt.Sprintf(promoteTemplate+"\n\n参考资料：\n%s", contextText)
	}
	return &schema.Message{Role: schema.System, Content: content}
}

func (a *AIHelper) GenerateResponse(userName string, ctx context.Context, userQuestion string) (*model.Message, error) {
	ctx = withTasks(tools.WithUserWorkspace(ctx, userName), userName, a.SessionID)
	a.mu.Lock()
	defer a.mu.Unlock()
	defer func() { a.messages = nil; a.extra = "" }()
	if err := a.prepare(ctx, userName, userQuestion); err != nil {
		return nil, err
	}
	ctx, turn, closeTools := a.modelForTurn(ctx, userName)
	defer closeTools()
	messages := a.buildMessagesWithRAG(ctx, userQuestion)
	schemaMsg, err := turn.GenerateResponse(ctx, messages)
	if err != nil {
		return nil, err
	}
	if schemaMsg == nil {
		return nil, fmt.Errorf("empty assistant response")
	}
	modelMsg := utils.ConvertToModelMessage(a.SessionID, userName, schemaMsg)
	if err := mysql.DB.WithContext(ctx).Create(modelMsg).Error; err != nil {
		return nil, err
	}
	return modelMsg, nil
}

func (a *AIHelper) StreamResponse(userName string, ctx context.Context, cb StreamCallback, userQuestion string) (*model.Message, error) {

	//调用存储函数
	ctx = withTasks(tools.WithUserWorkspace(ctx, userName), userName, a.SessionID)
	a.mu.Lock()
	defer a.mu.Unlock()
	defer func() { a.messages = nil; a.extra = "" }()
	if err := a.prepare(ctx, userName, userQuestion); err != nil {
		return nil, err
	}
	ctx, turn, closeTools := a.modelForTurn(ctx, userName)
	defer closeTools()
	messages := a.buildMessagesWithRAG(ctx, userQuestion)
	content, err := turn.StreamResponse(ctx, messages, cb)
	if err != nil {
		return nil, err
	}
	//转化成model.Message
	modelMsg := &model.Message{
		SessionID: a.SessionID,
		UserName:  userName,
		Content:   content,
		IsUser:    false,
	}

	//调用存储函数
	if err := mysql.DB.WithContext(ctx).Create(modelMsg).Error; err != nil {
		return nil, err
	}
	return modelMsg, nil
}

// GetModelType 获取模型类型
func (a *AIHelper) GetModelType() string {
	return a.model.GetModelType()
}
