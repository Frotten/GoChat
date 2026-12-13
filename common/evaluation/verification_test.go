package evaluation

import (
	"GopherAI/common/aihelper"
	"context"
	"github.com/cloudwego/eino/schema"
	"strings"
	"testing"
)

func TestFixtureFailureAndCost(t *testing.T) {
	ds, err := GetDataset("default")
	if err != nil || len(ds.Cases) != 40 {
		t.Fatal(err)
	}
	r := Runner{Model: &stubAIModel{replies: map[string]string{"edit": "已完成"}}}
	got := r.runCase(context.Background(), CaseDefinition{Input: "edit", ExpectedFiles: map[string]string{"a": "text"}})
	if got.Passed || !got.Metrics.FalseSuccess {
		t.Fatal(got)
	}
	t.Setenv("GOAI_INPUT_COST_PER_MILLION", "1")
	t.Setenv("GOAI_OUTPUT_COST_PER_MILLION", "2")
	s := summarize([]CaseResult{{Passed: true, LatencyMs: 4, Metrics: CaseMetrics{InputTokens: 1000000}}, {LatencyMs: 20}})
	if s.P95 != 20 || s.Cost == nil || *s.Cost != 1 {
		t.Fatal(s)
	}
}

// Exercise routing and fixture isolation without contacting a real model.
type scripted struct{ stubAIModel }

func (s scripted) GenerateResponse(_ context.Context, msgs []*schema.Message) (*schema.Message, error) {
	prompt := msgs[len(msgs)-1].Content
	answer := "已完成"
	switch {
	case strings.Contains(prompt, "路由 Agent"):
		answer = "DIRECT"
	case strings.Contains(prompt, "Plan 阶段"):
		answer = "1. 分析"
	}
	return &schema.Message{Role: schema.Assistant, Content: answer}, nil
}
func TestDefaultMatrix(t *testing.T) {
	ds, err := GetDataset("default")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"off", "auto", "always"} {
		ctx := context.WithValue(context.Background(), aihelper.ModeKey{}, mode)
		layer, err := aihelper.NewTaskLayerModel(ctx, &scripted{})
		if err != nil {
			t.Fatal(err)
		}
		r := Runner{Model: layer}
		results, summary, err := r.RunDataset(ctx, ds)
		if err != nil || summary.TotalCases != 40 || summary.FileCases != 16 || summary.FilePassed != 0 || summary.FalseSuccess != 16 {
			t.Fatalf("%s %v %+v", mode, err, summary)
		}
		for _, res := range results {
			if (res.Metrics.Route == "enhanced") != (mode == "always") {
				t.Fatal(mode, res.CaseID, res.Metrics.Route)
			}
		}
	}
}
