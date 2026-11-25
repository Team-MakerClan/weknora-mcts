package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
)

type inferenceTaskHandler struct {
	svc interfaces.WikiInferenceService
}

// NewInferenceTaskHandler adapts the inference service to the asynq TaskHandler
// interface. It is registered under the "mctsInfer" name.
func NewInferenceTaskHandler(svc interfaces.WikiInferenceService) interfaces.TaskHandler {
	return &inferenceTaskHandler{svc: svc}
}

func (h *inferenceTaskHandler) Handle(ctx context.Context, task *asynq.Task) error {
	var payload types.WikiInferencePayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil {
		return fmt.Errorf("decode mcts:infer payload: %w", err)
	}
	if payload.TenantID != 0 {
		ctx = context.WithValue(ctx, types.TenantIDContextKey, payload.TenantID)
	}
	return h.svc.ExecuteRun(ctx, payload.TenantID, payload.KnowledgeBaseID, payload.RunID)
}
