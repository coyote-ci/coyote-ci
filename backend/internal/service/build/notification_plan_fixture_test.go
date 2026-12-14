package build

import (
	"context"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository/memory"
)

type inlineFixturePlans struct {
	*memory.NotificationPlanningRepository
	builds *memory.BuildRepository
}

func (p inlineFixturePlans) CommitNotificationPlan(ctx context.Context, id string, status domain.BuildStatus, deliveries []domain.NotificationDelivery) (bool, error) {
	if _, err := p.builds.Create(ctx, domain.Build{ID: id, Status: status}); err != nil {
		return false, err
	}
	return p.NotificationPlanningRepository.CommitNotificationPlan(ctx, id, status, deliveries)
}

func newTestBuildNotificationService(cfg BuildNotificationConfig) (*BuildNotificationService, error) {
	ledger, ok := cfg.DeliveryRepo.(*memory.NotificationDeliveryRepository)
	if !ok {
		ledger = memory.NewNotificationDeliveryRepository()
	}
	if cfg.DeliveryRepo == nil {
		cfg.DeliveryRepo = ledger
	}
	builds := memory.NewBuildRepository()
	if cfg.PlanningRepo == nil {
		users, ok := cfg.UserRepo.(*memory.UserRepository)
		if !ok {
			users = memory.NewUserRepositoryWithNotificationLedger(ledger)
		}
		cfg.PlanningRepo = inlineFixturePlans{memory.NewNotificationPlanningRepository(builds, users), builds}
	}
	return NewBuildNotificationService(cfg)
}

func newTestNotificationRecoveryDrain(cfg NotificationRecoveryDrainConfig) (*NotificationRecoveryDrain, error) {
	if cfg.Notifier != nil && cfg.Notifier.plans == nil {
		users := memory.NewUserRepositoryWithNotificationLedger(memory.NewNotificationDeliveryRepository())
		cfg.Notifier.plans = memory.NewNotificationPlanningRepository(memory.NewBuildRepository(), users)
	}
	return NewNotificationRecoveryDrain(cfg)
}

var _ repository.NotificationPlanningRepository = inlineFixturePlans{}
