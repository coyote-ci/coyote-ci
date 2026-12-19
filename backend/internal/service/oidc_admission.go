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

func (s *UserService) WithOIDCAdmission(store repository.OIDCAdmissionRepository, validate func(domain.OIDCApproval) bool) *UserService {
	s.admission, s.validApproval = store, validate
	return s
}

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
		if s.catalogApproval != nil {
			return s.catalogApproval(ctx, id, *approval, actor, s.now().UTC())
		}
		if s.validApproval == nil || !s.validApproval(*approval) {
			return ErrInvalidOIDCApproval
		}
	}
	return s.admission.SetOIDCApproval(ctx, id, approval, actor, s.now().UTC())
}

func (s *UserService) BootstrapOIDCAdmins(ctx context.Context, emails map[string]struct{}, approval domain.OIDCApproval) error {
	if s.validApproval == nil || !s.validApproval(approval) || (approval.Method == domain.OIDCExactSubject && len(emails) != 1) {
		return ErrInvalidOIDCApproval
	}
	for email := range emails {
		actor := domain.AuditActor{Origin: domain.AuditOriginBootstrap, RequestID: uuid.NewString()}
		user, err := s.users.GetByEmail(ctx, email)
		if errors.Is(err, repository.ErrUserNotFound) {
			user, err = s.CreateUser(ctx, CreateUserInput{Email: email, GlobalRole: string(domain.GlobalRoleAdmin), AuditActor: &actor})
			if errors.Is(err, repository.ErrUserEmailConflict) {
				user, err = s.users.GetByEmail(ctx, email)
			}
		}
		if err != nil {
			return err
		}
		if identityErr := ValidateHumanIdentity(user, user.ID); identityErr != nil {
			if errors.Is(identityErr, repository.ErrInactiveHumanIdentity) {
				continue
			}
			return identityErr
		}
		if user.GlobalRole != domain.GlobalRoleAdmin {
			return repository.ErrOIDCApprovalConflict
		}
		approvalErr := s.SetOIDCApproval(ctx, user.ID, &approval, actor)
		if approvalErr != nil && !errors.Is(approvalErr, repository.ErrOIDCAlreadyBound) &&
			!errors.Is(approvalErr, repository.ErrOIDCApprovalRevoked) && !errors.Is(approvalErr, repository.ErrInactiveHumanIdentity) {
			return approvalErr
		}
	}
	return nil
}
