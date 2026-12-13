package aihelper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

const (
	defaultTaskMaxRound = 5
	maxStepAttempts     = 2
)

type TaskLayerModel struct {
	executor     AIModel
	control      AIModel
	router       AIModel
	planner      AIModel
	planRunner   compose.Runnable[*TaskState, *TaskState]
	stepRunner   compose.Runnable[*TaskState, *TaskState]
	finalRunner  compose.Runnable[*TaskState, *TaskState]
	modelType    string
	maxTaskRound int
}

type TaskState struct {
	Goal           string
	Messages       []*schema.Message `json:"-"`
	PlanRaw        string
	Plan           []TaskStep
	CurrentStep    int
	Observations   []Observation
	Round          int
	MaxRound       int
	Done           bool
	NeedUserInput  bool
	FinalAnswer    string
	LastError      string
	LastResult     string
	LastSuccessful bool
	TraceStart     int
	WriteFailed    bool
}

type TaskStep struct {
	ID          int
	Title       string
	Description string
	Status      string
	Attempts    int
}

type Observation struct {
	StepID  int
	Round   int
	Result  string
	Success bool
	Error   string
}

func NewTaskLayerModel(ctx context.Context, executor AIModel) (*TaskLayerModel, error) {
	m := &TaskLayerModel{
		executor: executor, control: executor, router: executor, planner: executor,
		modelType:    executor.GetModelType() + "+task",
		maxTaskRound: taskMaxRoundFromEnv(),
	}
	planRunner, err := m.buildPlanWorkflow(ctx)
	if err != nil {
		return nil, err
	}
	stepRunner, err := m.buildStepWorkflow(ctx)
	if err != nil {
		return nil, err
	}
	finalRunner, err := m.buildFinalWorkflow(ctx)
	if err != nil {
		return nil, err
	}
	m.planRunner = planRunner
	m.stepRunner = stepRunner
	m.finalRunner = finalRunner
	return m, nil
}

func (m *TaskLayerModel) GenerateResponse(ctx context.Context, messages []*schema.Message) (*schema.Message, error) {
	messages = normalizeMessages(messages)
	trace := toolTraceFromContext(ctx)
	if trace == nil {
		ctx, trace = WithToolTrace(ctx)
	}
	goal := strings.TrimSpace(latestUserContent(messages))
	resume := goal == "/继续" || strings.HasPrefix(goal, "/继续 ")
	selection, _ := ctx.Value(ReviewKey{}).(string)
	if ctx.Value(ModeKey{}) == "review" {
		selection = "analysis,evidence,risks"
	}
	if selection != "" {
		roles := ReviewRoles(selection)
		if len(roles) < 2 {
			return nil, fmt.Errorf("只读协作至少选择两个角色")
		}
		trace.Route = "review"
		return m.review(ctx, messages, roles)
	}
	if !resume && !m.shouldUseTaskLayer(ctx, messages) {
		trace.Route = "direct"
		if cb, ok := ctx.Value(streamKey{}).(StreamCallback); ok {
			text, err := m.executor.StreamResponse(ctx, messages, func(chunk string) {
				if !failedWrite(trace.Calls()) {
					cb(chunk)
				}
			})
			if failedWrite(trace.Calls()) {
				return writeFailure(), nil
			}
			return &schema.Message{Role: schema.Assistant, Content: text}, err
		}
		resp, err := m.executor.GenerateResponse(ctx, messages)
		if failedWrite(trace.Calls()) {
			return writeFailure(), nil
		}
		return resp, err
	}
	trace.Route = "enhanced"
	j := journal(ctx)
	state, err := j.start(ctx, resume)
	if err != nil {
		if resume && (errors.Is(err, errNoTask) || errors.Is(err, errUnknownWrite)) {
			return &schema.Message{Role: schema.Assistant, Content: err.Error()}, nil
		}
		return nil, err
	}
	if state == nil {
		progress(ctx, "正在制定计划")
		state, err = m.planRunner.Invoke(ctx, newTaskState(messages, m.maxTaskRound))
		if err != nil {
			return nil, err
		}
	} else {
		progress(ctx, "正在恢复任务")
		state.Messages = messages
		state.Messages = append(state.Messages, &schema.Message{Role: schema.User, Content: "继续原任务：" + state.Goal + "。用户补充：" + strings.TrimPrefix(goal, "/继续")})
	}
	if err = j.save(ctx, "running", state); err != nil {
		return nil, err
	}

	for !state.Done && !state.NeedUserInput && state.Round < state.MaxRound {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		progress(ctx, fmt.Sprintf("正在执行第 %d 步，共 %d 步", state.CurrentStep+1, len(state.Plan)))
		state, err = m.stepRunner.Invoke(ctx, state)
		if err != nil {
			return nil, err
		}
		state.Round++
		status := "running"
		if state.NeedUserInput {
			status = "waiting"
		} else if state.WriteFailed {
			status = "failed"
		}
		if err = j.save(ctx, status, state); err != nil {
			return nil, err
		}
		if state.WriteFailed {
			return writeFailure(), nil
		}
	}
	if !state.Done && !state.NeedUserInput && state.LastError == "" && state.Round >= state.MaxRound {
		state.LastError = "任务达到最大执行轮次，已停止继续执行"
	}

	if state.NeedUserInput {
		if strings.TrimSpace(state.FinalAnswer) == "" {
			state.FinalAnswer = strings.TrimSpace(state.LastResult)
		}
		if state.FinalAnswer == "" {
			state.FinalAnswer = "需要你补充更多信息后才能继续执行任务。"
		}
		return &schema.Message{
			Role:    schema.Assistant,
			Content: state.FinalAnswer + resumeHint(j),
		}, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if state.LastError != "" || state.CurrentStep < len(state.Plan) {
		if err = j.save(ctx, "failed", state); err != nil {
			return nil, err
		}
		return &schema.Message{Role: schema.Assistant, Content: fmt.Sprintf("任务未完成。已完成 %d/%d 步，请检查执行结果。", state.CurrentStep, len(state.Plan))}, nil
	}
	progress(ctx, "正在汇总结果")
	if cb, ok := ctx.Value(streamKey{}).(StreamCallback); ok {
		text, err := m.control.StreamResponse(ctx, buildFinalMessages(state), cb)
		if err != nil {
			return nil, err
		}
		if err = j.save(ctx, "completed", state); err != nil {
			return nil, err
		}
		return &schema.Message{Role: schema.Assistant, Content: text}, nil
	}
	state, err = m.finalRunner.Invoke(ctx, state)
	if err != nil {
		return nil, err
	}
	if err = j.save(ctx, "completed", state); err != nil {
		return nil, err
	}
	return &schema.Message{
		Role:    schema.Assistant,
		Content: state.FinalAnswer,
	}, nil
}

func (m *TaskLayerModel) StreamResponse(ctx context.Context, messages []*schema.Message, cb StreamCallback) (string, error) {
	sent := false
	ctx = context.WithValue(ctx, streamKey{}, StreamCallback(func(text string) { sent = true; cb(text) }))
	resp, err := m.GenerateResponse(ctx, messages)
	if err != nil {
		return "", err
	}
	if resp == nil {
		return "", nil
	}
	if !sent && resp.Content != "" {
		cb(resp.Content)
	}
	return resp.Content, nil
}

type streamKey struct{}
type ProgressKey struct{}

func progress(ctx context.Context, msg string) {
	if report, ok := ctx.Value(ProgressKey{}).(func(string)); ok {
		report(msg)
	}
}

func (m *TaskLayerModel) GetModelType() string {
	return m.modelType
}

func (m *TaskLayerModel) buildPlanWorkflow(ctx context.Context) (compose.Runnable[*TaskState, *TaskState], error) {
	wf := compose.NewWorkflow[*TaskState, *TaskState]()
	wf.AddLambdaNode("plan", compose.InvokableLambda(func(ctx context.Context, state *TaskState) (*TaskState, error) {
		resp, err := m.planner.GenerateResponse(ctx, buildPlanMessages(state))
		if err != nil {
			return nil, err
		}
		if resp != nil {
			state.PlanRaw = strings.TrimSpace(resp.Content)
		}
		state.Plan = parsePlanSteps(state.PlanRaw)
		if len(state.Plan) == 0 || len(state.Plan) > state.MaxRound {
			return nil, fmt.Errorf("任务计划无效或超过 %d 步", state.MaxRound)
		}
		return state, nil
	})).AddInput(compose.START)
	wf.End().AddInput("plan")
	return wf.Compile(ctx, compose.WithGraphName("AIHelperTaskPlanWorkflow"))
}

func (m *TaskLayerModel) buildStepWorkflow(ctx context.Context) (compose.Runnable[*TaskState, *TaskState], error) {
	wf := compose.NewWorkflow[*TaskState, *TaskState]()
	wf.AddLambdaNode("execute", compose.InvokableLambda(func(ctx context.Context, state *TaskState) (*TaskState, error) {
		if state.CurrentStep >= len(state.Plan) {
			state.Done = true
			return state, nil
		}
		state.Plan[state.CurrentStep].Status = "running"
		state.Plan[state.CurrentStep].Attempts++

		state.TraceStart = len(toolTraceFromContext(ctx).Calls())
		resp, err := m.executor.GenerateResponse(ctx, buildExecuteMessages(state))
		state.LastSuccessful = err == nil
		state.LastResult = ""
		if err != nil {
			state.LastError = err.Error()
			return state, nil
		}
		state.LastError = ""
		if resp != nil {
			state.LastResult = strings.TrimSpace(resp.Content)
		}
		return state, nil
	})).AddInput(compose.START)

	wf.AddLambdaNode("verify", compose.InvokableLambda(func(ctx context.Context, state *TaskState) (*TaskState, error) {
		calls := toolTraceFromContext(ctx).Calls()[state.TraceStart:]
		state.WriteFailed = failedWrite(calls)
		if state.WriteFailed || len(calls) > 0 && calls[len(calls)-1].Status == "failed" {
			state.LastSuccessful = false
			state.LastError = "工具执行或结果验证失败"
			state.LastResult = ""
		}
		return state, nil
	})).AddInput("execute")
	wf.AddLambdaNode("observe", compose.InvokableLambda(func(ctx context.Context, state *TaskState) (*TaskState, error) {
		if state.CurrentStep >= len(state.Plan) {
			state.Done = true
			return state, nil
		}
		stepID := state.Plan[state.CurrentStep].ID
		needUserInput := detectNeedUserInput(state.LastResult)
		success := !needUserInput && state.LastSuccessful && state.LastError == "" && state.LastResult != ""
		state.Observations = append(state.Observations, Observation{
			StepID:  stepID,
			Round:   state.Round + 1,
			Result:  state.LastResult,
			Success: success,
			Error:   state.LastError,
		})
		if needUserInput {
			state.NeedUserInput = true
			state.FinalAnswer = strings.TrimSpace(state.LastResult)
		}
		return state, nil
	})).AddInput("verify")

	wf.AddLambdaNode("revise", compose.InvokableLambda(func(ctx context.Context, state *TaskState) (*TaskState, error) {
		if state.CurrentStep >= len(state.Plan) {
			state.Done = true
			return state, nil
		}
		if state.NeedUserInput {
			state.Done = true
			return state, nil
		}
		current := &state.Plan[state.CurrentStep]
		if state.WriteFailed {
			current.Status = "failed"
			state.Done = true
			return state, nil
		}
		if state.LastSuccessful && state.LastError == "" && state.LastResult != "" {
			current.Status = "done"
			state.CurrentStep++
			if state.CurrentStep >= len(state.Plan) {
				state.Done = true
			}
			return state, nil
		}
		decision, revised := m.reviseAfterFailure(ctx, state)
		switch decision {
		case reviseDecisionNeedUserInput:
			state.NeedUserInput = true
			state.Done = true
			if strings.TrimSpace(state.FinalAnswer) == "" {
				state.FinalAnswer = strings.TrimSpace(revised)
			}
			if state.FinalAnswer == "" {
				state.FinalAnswer = strings.TrimSpace(state.LastResult)
			}
		case reviseDecisionReplan:
			if steps := parsePlanSteps(revised); len(steps) > 0 && len(steps) <= state.MaxRound-state.Round-1 {
				for i := range steps {
					steps[i].ID = i + 1
				}
				state.Plan = steps
				state.PlanRaw = revised
				state.CurrentStep = 0
			} else {
				current.Status = "failed"
				state.Done = true
				if state.LastError == "" {
					state.LastError = strings.TrimSpace(revised)
				}
			}
		case reviseDecisionRetry:
			if revised != "" {
				current.Description = revised
			}
			current.Status = "pending"
		default:
			current.Status = "failed"
			state.Done = true
			if state.LastError == "" && revised != "" {
				state.LastError = revised
			}
		}
		return state, nil
	})).AddInput("observe")

	wf.End().AddInput("revise")
	return wf.Compile(ctx, compose.WithGraphName("AIHelperTaskStepWorkflow"))
}

func (m *TaskLayerModel) buildFinalWorkflow(ctx context.Context) (compose.Runnable[*TaskState, *TaskState], error) {
	wf := compose.NewWorkflow[*TaskState, *TaskState]()
	wf.AddLambdaNode("final", compose.InvokableLambda(func(ctx context.Context, state *TaskState) (*TaskState, error) {
		resp, err := m.control.GenerateResponse(ctx, buildFinalMessages(state))
		if err != nil {
			state.FinalAnswer = fallbackFinalAnswer(state)
			return state, nil
		}
		if resp == nil || strings.TrimSpace(resp.Content) == "" {
			state.FinalAnswer = fallbackFinalAnswer(state)
			return state, nil
		}
		state.FinalAnswer = strings.TrimSpace(resp.Content)
		return state, nil
	})).AddInput(compose.START)
	wf.End().AddInput("final")
	return wf.Compile(ctx, compose.WithGraphName("AIHelperTaskFinalWorkflow"))
}

func newTaskState(messages []*schema.Message, maxRound int) *TaskState {
	if maxRound <= 0 {
		maxRound = defaultTaskMaxRound
	}
	return &TaskState{
		Goal:     latestUserContent(messages),
		Messages: messages,
		MaxRound: maxRound,
	}
}

func buildPlanMessages(state *TaskState) []*schema.Message {
	msgs := planningContext(state)
	msgs = append(msgs, &schema.Message{
		Role: schema.User,
		Content: "你现在处于 Plan 阶段。请为用户目标制定一个简洁、可执行的步骤列表。\n" +
			"这是内部计划，请仅输出 JSON 对象 {\"steps\":[\"步骤一\",\"步骤二\"]}。不要调用工具或直接完成任务。最多 " + strconv.Itoa(state.MaxRound) + " 步。\n\n用户目标：\n" + state.Goal,
	})
	return msgs
}

func buildExecuteMessages(state *TaskState) []*schema.Message {
	step := state.Plan[state.CurrentStep]
	msgs := append([]*schema.Message{}, state.Messages...)
	msgs = append(msgs, &schema.Message{
		Role: schema.User,
		Content: fmt.Sprintf(
			"你现在处于 Execute 阶段。只执行当前步骤，不要额外扩展其它步骤。\n\n当前步骤：%s\n\n已观察到的结果：\n%s",
			step.Description,
			formatObservations(state.Observations),
		),
	})
	return msgs
}

func buildFinalMessages(state *TaskState) []*schema.Message {
	msgs := append([]*schema.Message{}, state.Messages...)
	msgs = append(msgs, &schema.Message{
		Role: schema.User,
		Content: fmt.Sprintf(
			"你现在处于 Final 阶段。请基于执行结果给用户一个自然、简洁、真实的最终回复。\n"+
				"不要编造未完成的内容；如果有失败或限制，请明确说明。\n\n任务目标：\n%s\n\n计划：\n%s\n\n执行观察：\n%s\n\n最后错误：%s",
			state.Goal,
			formatPlan(state.Plan),
			formatObservations(state.Observations),
			state.LastError,
		),
	})
	return msgs
}

type reviseDecision string

const (
	reviseDecisionRetry         reviseDecision = "retry"
	reviseDecisionReplan        reviseDecision = "replan"
	reviseDecisionNeedUserInput reviseDecision = "need_user_input"
	reviseDecisionAbort         reviseDecision = "abort"
)

func (m *TaskLayerModel) reviseAfterFailure(ctx context.Context, state *TaskState) (reviseDecision, string) {
	current := state.Plan[state.CurrentStep]
	if current.Attempts >= maxStepAttempts {
		resp, err := m.planner.GenerateResponse(ctx, buildReviseMessages(state))
		if err != nil {
			return reviseDecisionAbort, err.Error()
		}
		raw := ""
		if resp != nil {
			raw = strings.TrimSpace(resp.Content)
		}
		decision, payload := parseReviseDecision(raw)
		if decision != reviseDecisionRetry {
			return decision, payload
		}
	}
	if current.Attempts < maxStepAttempts {
		return reviseDecisionRetry, current.Description
	}
	return reviseDecisionAbort, "步骤多次执行失败，已停止继续执行"
}

func buildReviseMessages(state *TaskState) []*schema.Message {
	step := state.Plan[state.CurrentStep]
	msgs := planningContext(state)
	msgs = append(msgs, &schema.Message{
		Role: schema.User,
		Content: fmt.Sprintf(
			"你现在处于 Revise 阶段。当前步骤执行失败，请决定下一步如何处理。\n"+
				"只输出以下格式之一：\n"+

				"REPLAN: <只包含尚未完成步骤的 JSON 对象，结构与初始计划相同>\n"+
				"NEED_USER_INPUT: <需要向用户确认的问题>\n"+
				"ABORT: <无法继续的原因>\n\n"+
				"任务目标：\n%s\n\n当前计划：\n%s\n\n当前步骤：%s\n\n已尝试次数：%d\n\n最近错误：%s\n\n最近结果：%s\n\n执行观察：\n%s",
			state.Goal,
			formatPlan(state.Plan),
			step.Description,
			step.Attempts,
			state.LastError,
			state.LastResult,
			formatObservations(state.Observations),
		),
	})
	return msgs
}

func parseReviseDecision(raw string) (reviseDecision, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return reviseDecisionAbort, "修订阶段没有返回有效决策"
	}
	upper := strings.ToUpper(raw)
	switch {
	case strings.HasPrefix(upper, "RETRY:"):
		return reviseDecisionRetry, strings.TrimSpace(raw[len("RETRY:"):])
	case strings.HasPrefix(upper, "REPLAN:"):
		payload := strings.TrimSpace(raw[len("REPLAN:"):])
		if payload == "" {
			lines := strings.Split(raw, "\n")
			if len(lines) > 1 {
				payload = strings.TrimSpace(strings.Join(lines[1:], "\n"))
			}
		}
		return reviseDecisionReplan, payload
	case strings.HasPrefix(upper, "NEED_USER_INPUT:"):
		return reviseDecisionNeedUserInput, strings.TrimSpace(raw[len("NEED_USER_INPUT:"):])
	case strings.HasPrefix(upper, "ABORT:"):
		return reviseDecisionAbort, strings.TrimSpace(raw[len("ABORT:"):])
	default:

		return reviseDecisionAbort, raw
	}
}

func detectNeedUserInput(result string) bool {
	result = strings.TrimSpace(result)
	if result == "" {
		return false
	}
	upper := strings.ToUpper(result)
	if strings.Contains(upper, "NEED_USER_INPUT") {
		return true
	}
	lower := strings.ToLower(result)
	hints := []string{
		"需要你提供", "需要你补充", "需要你确认", "需要你输入",
		"请提供", "请补充", "请确认", "请告诉我", "请说明",
		"能否提供", "是否可以提供", "请用户", "等待用户",
		"need your", "need user input", "please provide", "please confirm",
	}
	for _, hint := range hints {
		if strings.Contains(lower, strings.ToLower(hint)) {
			return true
		}
	}
	return false
}

// The internal planner has a separate output contract from user-facing messages.
func planningContext(state *TaskState) []*schema.Message {
	out := []*schema.Message{{Role: schema.System, Content: "你是只读计划助手。只输出要求的计划或决策，不执行外部操作。"}}
	for _, msg := range state.Messages {
		if msg.Role != schema.System {
			out = append(out, msg)
		}
	}
	return out
}
func parsePlanSteps(raw string) []TaskStep {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "```") {
		raw = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(raw, "```json"), "```"), "```"))
	}
	var plan struct {
		Steps []string `json:"steps"`
	}
	if strings.HasPrefix(raw, "{") {
		if json.Unmarshal([]byte(raw), &plan) != nil {
			return nil
		}
	} else {
		// Compatibility with providers that return numbered lists.
		for _, line := range strings.Split(raw, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			rest := strings.TrimLeft(line, "0123456789")
			if len(rest) == len(line) {
				return nil
			}
			item := strings.TrimLeft(rest, ".、)）")
			if item == rest {
				return nil
			}
			plan.Steps = append(plan.Steps, strings.TrimSpace(item))
		}
	}
	steps := make([]TaskStep, 0, len(plan.Steps))
	for _, item := range plan.Steps {
		item = strings.TrimSpace(item)
		if item == "" || len([]rune(item)) > 2048 {
			return nil
		}
		steps = append(steps, TaskStep{ID: len(steps) + 1, Title: item, Description: item, Status: "pending"})
	}
	return steps
}

func fallbackFinalAnswer(state *TaskState) string {
	if len(state.Observations) == 0 {
		if state.LastError != "" {
			return "任务执行失败：" + state.LastError
		}
		return "任务没有产生可用结果。"
	}
	last := state.Observations[len(state.Observations)-1]
	if last.Success {
		return last.Result
	}
	if last.Error != "" {
		return "任务执行失败：" + last.Error
	}
	return "任务没有成功完成。"
}

func formatPlan(plan []TaskStep) string {
	if len(plan) == 0 {
		return "无"
	}
	var b strings.Builder
	for _, step := range plan {
		fmt.Fprintf(&b, "%d. [%s] %s\n", step.ID, step.Status, step.Description)
	}
	return strings.TrimSpace(b.String())
}

func formatObservations(observations []Observation) string {
	if len(observations) == 0 {
		return "暂无"
	}
	var b strings.Builder
	for _, obs := range observations {
		if obs.Success {
			_, _ = fmt.Fprintf(&b, "- step=%d round=%d success=true result=%s\n", obs.StepID, obs.Round, obs.Result)
		} else {
			_, _ = fmt.Fprintf(&b, "- step=%d round=%d success=false error=%s result=%s\n", obs.StepID, obs.Round, obs.Error, obs.Result)
		}
	}
	return strings.TrimSpace(b.String())
}

type taskLayerDecision string

const (
	taskLayerDecisionEnhanced taskLayerDecision = "ENHANCED"
	taskLayerDecisionDirect   taskLayerDecision = "DIRECT"
)

func (m *TaskLayerModel) shouldUseTaskLayer(ctx context.Context, messages []*schema.Message) bool {
	mode, _ := ctx.Value(ModeKey{}).(string)
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(os.Getenv("GOAI_TASK_LAYER")))
	}
	switch mode {
	case "off", "false", "0", "disable", "disabled":
		return false
	case "always", "true", "1", "enable", "enabled":
		return true
	}

	goal := latestUserContent(messages)
	if goal == "" {
		return false
	}

	resp, err := m.router.GenerateResponse(ctx, buildTaskLayerDecisionMessages(messages))
	if err != nil || resp == nil {
		return false
	}
	return parseTaskLayerDecision(resp.Content) == taskLayerDecisionEnhanced
}

func buildTaskLayerDecisionMessages(messages []*schema.Message) []*schema.Message {
	msgs := append([]*schema.Message{}, messages...)
	msgs = append(msgs, &schema.Message{
		Role: schema.User,
		Content: "你现在是任务复杂度路由 Agent。请判断下面的用户请求是否需要开启增强思考模式。\n" +
			"增强思考模式适用于：需要规划多个步骤、调用工具、修改外部状态、验证结果，或失败后可能需要调整方案的任务。\n" +
			"普通模式适用于：闲聊、简单问答、单步且无需工具或验证即可直接回答的请求。\n" +
			"请结合对话上下文和任务语义进行判断，不要只根据关键词判断，也不要执行用户请求或调用工具。\n" +
			"只允许输出一个单词：需要增强思考时输出 ENHANCED，否则输出 DIRECT。\n\n" +
			"用户请求：\n" + latestUserContent(messages),
	})
	return msgs
}

func parseTaskLayerDecision(raw string) taskLayerDecision {
	decision := strings.ToUpper(strings.TrimSpace(raw))
	decision = strings.TrimSpace(strings.Trim(decision, "`*_ \t\r\n"))
	switch decision {
	case string(taskLayerDecisionEnhanced):
		return taskLayerDecisionEnhanced
	default:
		return taskLayerDecisionDirect
	}
}

func latestUserContent(messages []*schema.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i] != nil && messages[i].Role == schema.User {
			return strings.TrimSpace(messages[i].Content)
		}
	}
	return ""
}

func taskMaxRoundFromEnv() int {
	raw := strings.TrimSpace(os.Getenv("GOAI_TASK_MAX_ROUND"))
	if raw == "" {
		return defaultTaskMaxRound
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return defaultTaskMaxRound
	}
	return n
}

func writeFailure() *schema.Message {
	return &schema.Message{Role: schema.Assistant, Content: "文件操作失败或未通过校验，请检查当前文件内容。已停止自动重试。"}
}

func resumeHint(j *taskJournal) string {
	if j == nil {
		return ""
	}
	return "\n请以 /继续 加空格和补充信息恢复此任务。"
}
