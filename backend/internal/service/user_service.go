package service

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

var ErrUserEmailRequired = errors.New("email is required")
var ErrUserGlobalRoleInvalid = errors.New("global_role must be one of admin, user")
var ErrUserNotPreauthorized = errors.New("user is not preauthorized")

type UserService struct {
	admission       repository.OIDCAdmissionRepository
	validApproval   func(domain.OIDCApproval) bool
	catalogApproval func(context.Context, string, domain.OIDCApproval, domain.AuditActor, time.Time) error
	catalogAdmit    func(context.Context, domain.AuthProviderAdmission, time.Time) (domain.User, error)
	recoveryPins    func(context.Context) ([]domain.OIDCRegistrationPin, error)
	users           repository.UserRepository
	now             func() time.Time
}

func NewUserService(users repository.UserRepository) *UserService {
	return &UserService{users: users, now: time.Now}
}

type CreateUserInput struct {
	Email       string
	DisplayName *string
	GlobalRole  string
	AuditActor  *domain.AuditActor
}

type UpdateUserInput struct {
	DisplayName OptionalStringPatch
	GlobalRole  *string
	AuditActor  *domain.AuditActor
}

func (s *UserService) CreateUser(ctx context.Context, input CreateUserInput) (domain.User, error) {
	email := NormalizeEmail(input.Email)
	if email == "" {
		return domain.User{}, ErrUserEmailRequired
	}
	role, err := normalizeGlobalRole(input.GlobalRole)
	if err != nil {
		return domain.User{}, err
	}

	now := s.now().UTC()
	user := domain.User{
		ID:          uuid.NewString(),
		Email:       email,
		DisplayName: normalizeStringPtr(input.DisplayName),
		GlobalRole:  role,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if input.AuditActor != nil {
		return s.users.CreateAudited(ctx, user, *input.AuditActor)
	}
	return s.users.Create(ctx, user)
}

func (s *UserService) ListUsers(ctx context.Context) ([]domain.User, error) {
	return s.users.List(ctx)
}

func (s *UserService) GetUser(ctx context.Context, id string) (domain.User, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return domain.User{}, repository.ErrUserNotFound
	}
	return s.users.GetByID(ctx, trimmed)
}

func (s *UserService) UpdateUser(ctx context.Context, id string, input UpdateUserInput) (domain.User, error) {
	trimmedID := strings.TrimSpace(id)
	if trimmedID == "" {
		return domain.User{}, repository.ErrUserNotFound
	}

	patch := repository.UserPatch{SetDisplayName: input.DisplayName.Set, UpdatedAt: s.now().UTC(), AuditActor: input.AuditActor}
	if input.DisplayName.Set {
		patch.DisplayName = normalizeStringPtr(input.DisplayName.Value)
	}
	if input.GlobalRole != nil {
		role, roleErr := normalizeGlobalRole(*input.GlobalRole)
		if roleErr != nil {
			return domain.User{}, roleErr
		}
		patch.GlobalRole = &role
	}

	return s.users.Update(ctx, trimmedID, patch)
}

func (s *UserService) SetHumanStatus(ctx context.Context, id string, status domain.PrincipalStatus, actor domain.AuditActor) (domain.User, error) {
	if uuid.Validate(id) != nil {
		return domain.User{}, repository.ErrUserNotFound
	}
	return s.users.SetHumanStatus(ctx, id, status, actor, s.now().UTC())
}

func (s *UserService) ResolveHeaderUser(ctx context.Context, email string, displayName *string) (domain.User, error) {
	return s.resolveHeaderUser(ctx, email)
}

func (s *UserService) ResolveOIDCUser(ctx context.Context, issuer, subject, email string, displayName *string, admission domain.OIDCAdmission) (domain.User, error) {
	email = NormalizeEmail(email)
	if strings.TrimSpace(issuer) == "" || strings.TrimSpace(subject) == "" {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	user, err := s.users.ResolveOIDC(ctx, issuer, subject, email, normalizeStringPtr(displayName), s.now().UTC(), admission)
	if errors.Is(err, repository.ErrUserNotFound) {
		return domain.User{}, ErrUserNotPreauthorized
	}
	return user, err
}

func (s *UserService) AdmitOIDCUser(ctx context.Context, evidence domain.AuthProviderAdmission) (domain.User, error) {
	if s.catalogAdmit == nil {
		return s.ResolveOIDCUser(ctx, evidence.Issuer, evidence.Subject, evidence.Email, evidence.DisplayName, evidence.OIDC)
	}
	evidence.Email = NormalizeEmail(evidence.Email)
	evidence.DisplayName = normalizeStringPtr(evidence.DisplayName)
	user, err := s.catalogAdmit(ctx, evidence, s.now().UTC())
	if errors.Is(err, repository.ErrUserNotFound) {
		return domain.User{}, ErrUserNotPreauthorized
	}
	return user, err
}

func (s *UserService) BootstrapAdmins(ctx context.Context, emails map[string]struct{}) error {
	for email := range emails {
		normalizedEmail := NormalizeEmail(email)
		if normalizedEmail == "" {
			continue
		}
		actor := domain.AuditActor{Origin: domain.AuditOriginBootstrap, RequestID: uuid.NewString()}

		user, err := s.users.GetByEmail(ctx, normalizedEmail)
		if errors.Is(err, repository.ErrUserNotFound) {
			_, createErr := s.CreateUser(ctx, CreateUserInput{
				Email:      normalizedEmail,
				GlobalRole: string(domain.GlobalRoleAdmin),
				AuditActor: &actor,
			})
			if createErr == nil {
				continue
			}
			if !errors.Is(createErr, repository.ErrUserEmailConflict) {
				return createErr
			}
			user, err = s.users.GetByEmail(ctx, normalizedEmail)
		}
		if err != nil {
			return err
		}
		if user.Email != normalizedEmail {
			return repository.ErrInvalidHumanIdentity
		}
		identityErr := ValidateHumanIdentity(user, user.ID)
		if errors.Is(identityErr, repository.ErrInactiveHumanIdentity) {
			log.Printf("bootstrap skipped inactive human principal %s", user.ID)
			continue
		}
		if identityErr != nil {
			return identityErr
		}
		if user.GlobalRole == domain.GlobalRoleAdmin {
			continue
		}

		role := domain.GlobalRoleAdmin
		if _, updateErr := s.users.Update(ctx, user.ID, repository.UserPatch{ExpectedEmail: &normalizedEmail, GlobalRole: &role, UpdatedAt: s.now().UTC(), RequireActive: true, AuditActor: &actor}); errors.Is(updateErr, repository.ErrInactiveHumanIdentity) {
			log.Printf("bootstrap skipped inactive human principal %s", user.ID)
		} else if updateErr != nil {
			return updateErr
		}
	}
	return nil
}

func (s *UserService) resolveHeaderUser(ctx context.Context, email string) (domain.User, error) {
	normalizedEmail := NormalizeEmail(email)
	if normalizedEmail == "" {
		return domain.User{}, ErrUserEmailRequired
	}

	user, err := s.users.GetByEmail(ctx, normalizedEmail)
	if errors.Is(err, repository.ErrUserNotFound) {
		return domain.User{}, ErrUserNotPreauthorized
	}
	if err != nil {
		return domain.User{}, err
	}
	if user.Email != normalizedEmail {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	if identityErr := ValidateHumanIdentity(user, user.ID); identityErr != nil {
		return domain.User{}, identityErr
	}

	return user, nil
}

func ValidateHumanIdentity(user domain.User, expectedID string) error {
	if !user.HasValidHumanPrincipal() || user.ID != expectedID {
		return repository.ErrInvalidHumanIdentity
	}
	if user.PrincipalStatus != domain.PrincipalStatusActive {
		return repository.ErrInactiveHumanIdentity
	}
	return nil
}

func IsHumanIdentityRejection(err error) bool {
	return errors.Is(err, repository.ErrUserNotFound) || errors.Is(err, repository.ErrInvalidHumanIdentity) ||
		errors.Is(err, repository.ErrInactiveHumanIdentity) || errors.Is(err, ErrUserNotPreauthorized)
}

func NormalizeEmail(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func normalizeGlobalRole(value string) (domain.GlobalRole, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return domain.GlobalRoleUser, nil
	}
	switch domain.GlobalRole(trimmed) {
	case domain.GlobalRoleAdmin, domain.GlobalRoleUser:
		return domain.GlobalRole(trimmed), nil
	default:
		return "", ErrUserGlobalRoleInvalid
	}
}
