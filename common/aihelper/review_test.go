package aihelper

import (
	"context"
	"github.com/cloudwego/eino/schema"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReviewHasNoExecutor(t *testing.T) {
	var count atomic.Int32
	ctx := context.WithValue(context.Background(), ReviewKey{}, "analysis,analysis,risks")
	base := &fakeAIModel{generate: func(context.Context, []*schema.Message) (*schema.Message, error) {
		t.Fatal("tool executor called")
		return nil, nil
	}}
	layer, err := NewTaskLayerModel(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	layer.planner = &fakeAIModel{generate: func(ctx context.Context, msgs []*schema.Message) (*schema.Message, error) {
		count.Add(1)
		return &schema.Message{Content: "意见"}, nil
	}}
	layer.control = &fakeAIModel{generate: func(ctx context.Context, msgs []*schema.Message) (*schema.Message, error) {
		s := latestUserContent(msgs)
		if !strings.Contains(s, "需求分析：意见") || !strings.Contains(s, "边界检查：意见") || strings.Contains(s, "证据核对：意见") {
			t.Fatal(s)
		}
		return &schema.Message{Content: "复核完成"}, nil
	}}
	got, err := layer.GenerateResponse(ctx, []*schema.Message{{Role: schema.User, Content: "test"}})
	if err != nil || got.Content != "复核完成" || count.Load() != 2 {
		t.Fatal(err, count.Load())
	}
}
