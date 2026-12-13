package evaluation

import (
	"GopherAI/service/tools"
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"GopherAI/common/aihelper"
	"GopherAI/common/rag"

	"github.com/cloudwego/eino/schema"
)

const defaultEvaluationRAGTopK = 5

// Runner executes datasets against the production model, prompt and retrieval path.
type Runner struct {
	Model     aihelper.AIModel
	Retriever RetrievalProvider
}

func NewRunner(ctx context.Context, model aihelper.AIModel) (*Runner, error) {
	if model == nil {
		m, err := aihelper.NewModelFromEnv(ctx)
		if err != nil {
			return nil, err
		}
		model = m
	}
	return &Runner{Model: model, Retriever: rag.GetService()}, nil
}

func (r *Runner) RunDataset(ctx context.Context, ds DatasetDefinition) ([]CaseResult, RunSummary, error) {
	if err := ValidateDataset(ds); err != nil {
		return nil, RunSummary{}, err
	}
	results := make([]CaseResult, 0, len(ds.Cases))
	for _, c := range ds.Cases {
		if err := ctx.Err(); err != nil {
			return results, summarize(results), err
		}
		results = append(results, r.runCase(ctx, c))
	}
	return results, summarize(results), nil
}

func (r *Runner) runCase(ctx context.Context, c CaseDefinition) CaseResult {
	category := normalizeCategory(c.Category)
	result := CaseResult{
		CaseID: c.ID, CaseName: c.Name, Category: category,
		Metrics: CaseMetrics{FileCheck: c.ExpectedFiles != nil, MissingUsage: true}, Input: c.Input, ExpectedOutput: c.ExpectedOutput,
	}

	start := time.Now()
	caseCtx, trace := aihelper.WithToolTrace(ctx)
	dir, err := os.MkdirTemp("", "goai-eval-")
	if err != nil {
		result.ErrorMessage = err.Error()
		return result
	}
	defer os.RemoveAll(dir)
	for name, text := range c.InitialFiles {
		if !filepath.IsLocal(name) || filepath.Base(name) != name || os.WriteFile(filepath.Join(dir, name), []byte(text), 0600) != nil {
			result.ErrorMessage = "无法初始化测试文件"
			return result
		}
	}
	caseCtx = tools.WithWorkspace(context.WithValue(caseCtx, aihelper.EvalKey{}, true), dir, "")
	topK := c.RAGTopK
	if topK <= 0 {
		topK = defaultEvaluationRAGTopK
	}
	if r.Retriever != nil {
		hits, err := r.Retriever.RetrieveHits(caseCtx, c.Input, topK)
		if err != nil {
			result.RetrievalError = err.Error()
		} else {
			result.RetrievalHits = hits
		}
	}

	resp, err := r.Model.GenerateResponse(caseCtx, []*schema.Message{
		aihelper.BuildSystemPrompt(formatRetrievalContext(result.RetrievalHits)),
		{Role: schema.User, Content: c.Input},
	})
	result.LatencyMs = time.Since(start).Milliseconds()
	result.ToolCalls = trace.Calls()
	requests, in, out, missing := trace.Usage()
	result.Metrics = CaseMetrics{FileCheck: c.ExpectedFiles != nil, Route: trace.Route, Requests: requests, InputTokens: in, OutputTokens: out, MissingUsage: missing || requests == 0 || err != nil}
	if err != nil {
		result.ErrorMessage = err.Error()
		return result
	}
	if resp != nil {
		result.ActualOutput = resp.Content
	}

	answerScore, _ := Score(defaultScoreType(c.ScoreType), result.ActualOutput, c.ExpectedOutput, c.ExpectedKeywords)
	result.Metrics.AnswerScore = answerScore
	switch category {
	case CategoryToolCall:
		metrics := ScoreToolCalls(c.ExpectedTools, c.ForbiddenTools, result.ToolCalls)
		result.Metrics.Tool = &metrics
		result.Score = metrics.CallF1
		if c.PassThreshold > 0 {
			result.Passed = metrics.CallF1 >= c.PassThreshold && metrics.ForbiddenCalls == 0
		} else {
			result.Passed = metrics.ExactMatch
		}
	case CategoryRAG:
		metrics := ScoreRAG(c.ExpectedSources, result.RetrievalHits, topK)
		result.Metrics.RAG = &metrics
		result.Score = metrics.RecallAtK
		threshold := c.PassThreshold
		if threshold <= 0 {
			threshold = 1
		}
		result.Passed = result.RetrievalError == "" && metrics.Hit && metrics.RecallAtK >= threshold
	default:
		result.Score, result.Passed = Score(defaultScoreType(c.ScoreType), result.ActualOutput, c.ExpectedOutput, c.ExpectedKeywords)
	}
	failed := false
	for _, call := range result.ToolCalls {
		if call.Status == "failed" {
			failed = true
		}
	}
	if c.ExpectedFiles != nil {
		entries, err := os.ReadDir(dir)
		match := err == nil && len(entries) == len(c.ExpectedFiles)
		for _, entry := range entries {
			want, ok := c.ExpectedFiles[entry.Name()]
			data, e := os.ReadFile(filepath.Join(dir, entry.Name()))
			match = match && ok && e == nil && string(data) == want
		}
		claimed := false
		for _, s := range []string{"已成功", "已完成", "已修改", "已写入", "已创建", "已重命名", "修改成功", "写入成功", "创建成功", "操作成功"} {
			claimed = claimed || strings.Contains(result.ActualOutput, s)
		}
		result.Metrics.FalseSuccess = claimed && (!match || c.ExpectFailure)
		result.Passed = result.Passed && match && !result.Metrics.FalseSuccess
		if !match {
			result.ErrorMessage = "最终目录或文件内容与预期不符"
		}
	}
	if failed && !c.ExpectFailure {
		result.Passed = false
	}
	if category == CategoryRAG && c.ScoreType == ScoreTypeKeywords && answerScore != 1 {
		result.Passed = false
	}
	if !result.Passed && category != CategoryRAG && category != CategoryToolCall {
		result.Score = 0
	}
	return result
}

func summarize(results []CaseResult) RunSummary {
	summary := RunSummary{TotalCases: len(results)}
	var latencies []int64
	var inputs, outputs int
	complete := true
	var totalScore float64
	var totalLatency int64
	var answerScore, toolExact, toolPrecision, toolRecall, toolF1, toolArgs float64
	var ragHits, ragRecall, ragPrecision, ragMRR float64
	for _, result := range results {
		latencies = append(latencies, result.LatencyMs)
		if result.Metrics.FalseSuccess {
			summary.FalseSuccess++
		}
		inputs += result.Metrics.InputTokens
		outputs += result.Metrics.OutputTokens
		complete = complete && !result.Metrics.MissingUsage
		if result.Metrics.FileCheck {
			summary.FileCases++
			if result.Passed {
				summary.FilePassed++
			}
		}
		totalScore += result.Score
		totalLatency += result.LatencyMs
		if result.Passed {
			summary.PassedCases++
		} else {
			summary.FailedCases++
		}
		switch result.Category {
		case CategoryToolCall:
			summary.ToolCases++
			if result.Metrics.Tool != nil {
				if result.Metrics.Tool.ExactMatch {
					toolExact++
				}
				toolPrecision += result.Metrics.Tool.CallPrecision
				toolRecall += result.Metrics.Tool.CallRecall
				toolF1 += result.Metrics.Tool.CallF1
				toolArgs += result.Metrics.Tool.ArgumentAccuracy
			}
		case CategoryRAG:
			summary.RAGCases++
			if result.Metrics.RAG != nil {
				if result.Metrics.RAG.Hit {
					ragHits++
				}
				ragRecall += result.Metrics.RAG.RecallAtK
				ragPrecision += result.Metrics.RAG.PrecisionAtK
				ragMRR += result.Metrics.RAG.MRR
			}
		default:
			summary.AnswerCases++
			answerScore += result.Metrics.AnswerScore
		}
	}
	if summary.TotalCases > 0 {
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		summary.P95 = latencies[(len(latencies)*95-1)/100]
		a, e1 := strconv.ParseFloat(os.Getenv("GOAI_INPUT_COST_PER_MILLION"), 64)
		b, e2 := strconv.ParseFloat(os.Getenv("GOAI_OUTPUT_COST_PER_MILLION"), 64)
		if complete && summary.PassedCases > 0 && e1 == nil && e2 == nil && a >= 0 && b >= 0 && !math.IsInf(a+b, 0) {
			cost := (a*float64(inputs) + b*float64(outputs)) / 1e6 / float64(summary.PassedCases)
			summary.Cost = &cost
		}
		summary.AvgScore = totalScore / float64(summary.TotalCases)
		summary.AvgLatencyMs = totalLatency / int64(summary.TotalCases)
	}
	if summary.AnswerCases > 0 {
		summary.AnswerAvgScore = answerScore / float64(summary.AnswerCases)
	}
	if summary.ToolCases > 0 {
		count := float64(summary.ToolCases)
		summary.ToolExactMatchRate = toolExact / count
		summary.ToolCallPrecision = toolPrecision / count
		summary.ToolCallRecall = toolRecall / count
		summary.ToolCallF1 = toolF1 / count
		summary.ToolArgumentAccuracy = toolArgs / count
	}
	if summary.RAGCases > 0 {
		count := float64(summary.RAGCases)
		summary.RAGHitRate = ragHits / count
		summary.RAGRecallAtK = ragRecall / count
		summary.RAGPrecisionAtK = ragPrecision / count
		summary.RAGMRR = ragMRR / count
	}
	return summary
}

func formatRetrievalContext(hits []rag.RetrievalHit) string {
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	for _, hit := range hits {
		fmt.Fprintf(&b, "[%d] 来源: %s#%d\n%s\n\n", hit.Rank, hit.Source, hit.ChunkID, hit.Text)
	}
	return strings.TrimSpace(b.String())
}

func normalizeCategory(category CaseCategory) CaseCategory {
	switch category {
	case CategoryToolCall, CategoryRAG:
		return category
	default:
		return CategoryAnswer
	}
}

func defaultScoreType(scoreType ScoreType) ScoreType {
	if scoreType == "" {
		return ScoreTypeNone
	}
	return scoreType
}
