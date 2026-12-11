package worker

import (
	"context"

	"github.com/coyote-ci/coyote-ci/backend/internal/service/execution"
)

type synchronousExecutionService interface {
	ClaimRunnableStep(ctx context.Context) (WorkerRunnableStep, bool, error)
	ExecuteRunnableStep(ctx context.Context, step WorkerRunnableStep) (WorkerStepExecutionReport, error)
}

// SynchronousController adapts the existing worker execution path to the
// controller contract. It intentionally waits for a claimed step to finish.
type SynchronousController struct {
	service synchronousExecutionService
}

var _ execution.Controller = (*SynchronousController)(nil)

func NewSynchronousController(service synchronousExecutionService) *SynchronousController {
	return &SynchronousController{service: service}
}

func (c *SynchronousController) Reconcile(ctx context.Context) error {
	step, found, err := c.service.ClaimRunnableStep(ctx)
	if err != nil || !found {
		return err
	}
	_, executeErr := c.service.ExecuteRunnableStep(ctx, step)
	return executeErr
}
