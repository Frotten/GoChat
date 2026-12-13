package aihelper

import (
	"context"
	"fmt"
	"os"
	"strings"
)

func NewModelFromEnv(ctx context.Context) (AIModel, error) {
	if openAIType() == "ollama" && strings.TrimSpace(os.Getenv("OLLAMA_MODEL")) == "" {
		return nil, fmt.Errorf("OLLAMA_MODEL is required when OPENAI_TYPE=ollama")
	}
	baseModel, err := NewAgentModel(ctx)
	if err != nil {
		return nil, err
	}
	workflowModel, err := NewWorkflowAgentModel(ctx, baseModel)
	if err != nil {
		return nil, err
	}
	task, err := NewTaskLayerModel(ctx, workflowModel)
	if err != nil {
		return nil, err
	}
	plain, _, err := newChatModel(ctx)
	if err != nil {
		return nil, err
	}
	task.control = &controlModel{AIModel: workflowModel, plain: plain}
	task.router = task.control
	task.planner = task.control
	for key, target := range map[string]*AIModel{"GOAI_FINAL_MODEL": &task.control, "GOAI_ROUTER_MODEL": &task.router, "GOAI_PLANNER_MODEL": &task.planner} {
		if name := strings.TrimSpace(os.Getenv(key)); name != "" {
			m, _, err := namedModel(ctx, name)
			if err != nil {
				return nil, err
			}
			*target = &controlModel{AIModel: workflowModel, plain: m}
		}
	}
	return task, nil
}

func NewAIHelperFromEnv(ctx context.Context, sessionID string) (*AIHelper, error) {
	m, err := NewModelFromEnv(ctx)
	if err != nil {
		return nil, err
	}
	return NewAIHelper(m, sessionID), nil
}
