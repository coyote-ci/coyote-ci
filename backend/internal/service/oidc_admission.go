package service

import (
	"context"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

var ErrInvalidOIDCApproval = errors.New("invalid OIDC approval for the active registration")

func (s *UserService) WithCatalogOIDCAdmission(store repository.OIDCAdmissionRepository, approve func(context.Context, string, domain.OIDCApproval, domain.AuditActor, time.Time) error,
	admit func(context.Context, domain.AuthProviderAdmission, time.Time) (domain.User, error)) {
	s.admission, s.catalogApproval, s.catalogAdmit = store, approve, admit
}

func (s *UserService) OIDCApproval(ctx context.Context, id string) (*domain.OIDCApproval, error) {
	if s.admission == nil {
		return nil, ErrInvalidOIDCApproval
	}
	if uuid.Validate(id) != nil {
		return nil, repository.ErrUserNotFound
	}
	if _, err := s.users.GetByID(ctx, id); err != nil {
		return nil, err
	}
	return s.admission.GetOIDCApproval(ctx, id)
}

func (s *UserService) WithRecoveryOIDCRegistrationPins(list func(context.Context) ([]domain.OIDCRegistrationPin, error)) {
	s.recoveryPins = list
}

func (s *UserService) RecoveryOIDCRegistrationPins(ctx context.Context) ([]domain.OIDCRegistrationPin, error) {
	if _, recovery := domain.LocalRecoveryIdentityFromContext(ctx); !recovery || s.recoveryPins == nil {
		return nil, ErrInvalidOIDCApproval
	}
	return s.recoveryPins(ctx)
}

func (s *UserService) SetOIDCApproval(ctx context.Context, id string, approval *domain.OIDCApproval, actor domain.AuditActor) error {
	if uuid.Validate(id) != nil {
		return repository.ErrUserNotFound
	}
	if s.admission == nil {
		return ErrInvalidOIDCApproval
	}
	if _, recovery := domain.LocalRecoveryIdentityFromContext(ctx); recovery {
		return s.admission.SetOIDCApproval(ctx, id, approval, actor, s.now().UTC())
	}
	if approval != nil {
		if s.catalogApproval == nil {
			return ErrInvalidOIDCApproval
		}
		return s.catalogApproval(ctx, id, *approval, actor, s.now().UTC())
	}
	return s.admission.SetOIDCApproval(ctx, id, approval, actor, s.now().UTC())
}
