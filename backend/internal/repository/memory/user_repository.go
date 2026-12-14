package memory

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type UserRepository struct {
	mu                 sync.RWMutex
	users              map[string]domain.User
	bindings           map[string][2]string
	registrations      map[string]domain.OIDCRegistrationPin
	approvals          map[string]domain.OIDCApproval
	revokedApprovals   map[string]bool
	notificationLedger *NotificationDeliveryRepository
	apiTokenRepos      []*APITokenRepository
}

func NewUserRepository() *UserRepository {
	return &UserRepository{users: map[string]domain.User{}, bindings: map[string][2]string{},
		registrations: map[string]domain.OIDCRegistrationPin{}, approvals: map[string]domain.OIDCApproval{}, revokedApprovals: map[string]bool{}}
}

func NewUserRepositoryWithNotificationLedger(ledger *NotificationDeliveryRepository) *UserRepository {
	users := NewUserRepository()
	users.notificationLedger = ledger
	return users
}

func (r *UserRepository) ResolveOIDC(_ context.Context, issuer, subject, email string, name *string, now time.Time, admission domain.OIDCAdmission) (domain.User, error) {
	if issuer == "" || subject == "" {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	binding := [2]string{issuer, subject}
	pin := r.registrations[admission.RegistrationID]
	scopedIssuer := pin.Issuer == issuer || (pin.Issuer == "https://accounts.google.com" && issuer == "accounts.google.com")
	var user domain.User
	for id, candidate := range r.users {
		if r.bindings[id] == binding {
			user = candidate
			break
		}
		if _, bound := r.bindings[id]; bound {
			continue
		}
		approval := r.approvals[id]
		if scopedIssuer && approval.Matches(admission, issuer, subject, email, candidate.Email) &&
			(user.ID == "" || approval.Method == domain.OIDCExactSubject) {
			user = candidate
		}
	}
	if user.ID == "" {
		return domain.User{}, repository.ErrUserNotFound
	}
	if user.PrincipalStatus != domain.PrincipalStatusActive {
		return domain.User{}, repository.ErrInactiveHumanIdentity
	}
	if existing, bound := r.bindings[user.ID]; bound {
		if existing != binding {
			return domain.User{}, repository.ErrInvalidHumanIdentity
		}
	} else {
		r.bindings[user.ID] = binding
		delete(r.approvals, user.ID)
	}
	if name != nil && (user.DisplayName == nil || *user.DisplayName != *name) {
		user.DisplayName = name
		user.UpdatedAt = now
		r.users[user.ID] = user
	}
	return user, nil
}

func (r *UserRepository) Create(_ context.Context, user domain.User) (domain.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if user.ID == "" {
		user.ID = uuid.NewString()
	}
	if r.emailExistsLocked(user.Email, "") {
		return domain.User{}, repository.ErrUserEmailConflict
	}
	if _, exists := r.users[user.ID]; exists {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	if user.GlobalRole == "" {
		user.GlobalRole = domain.GlobalRoleUser
	}
	user.PrincipalID = user.ID
	user.PrincipalKind = domain.PrincipalKindHuman
	user.PrincipalStatus = domain.PrincipalStatusActive
	user.AuthGeneration = 1
	if !user.HasValidHumanPrincipal() {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	r.users[user.ID] = user
	return user, nil
}

func (r *UserRepository) PinOIDCRegistration(_ context.Context, pin domain.OIDCRegistrationPin) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.registrations[pin.RegistrationID]; ok && existing != pin {
		return repository.ErrOIDCRegistrationConflict
	}
	for id, existing := range r.registrations {
		if id != pin.RegistrationID && existing.Issuer == pin.Issuer {
			return repository.ErrOIDCRegistrationConflict
		}
	}
	r.registrations[pin.RegistrationID] = pin
	return nil
}

func (r *UserRepository) GetOIDCApproval(_ context.Context, id string) (*domain.OIDCApproval, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if approval, ok := r.approvals[id]; ok {
		return &approval, nil
	}
	return nil, nil
}

func (r *UserRepository) SetOIDCApproval(_ context.Context, id string, approval *domain.OIDCApproval, actor domain.AuditActor, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	user, found := r.users[id]
	if !found {
		return repository.ErrUserNotFound
	}
	current, exists := r.approvals[id]
	if approval == nil {
		if exists {
			delete(r.approvals, id)
			r.revokedApprovals[id] = true
		}
		return nil
	}
	if user.PrincipalStatus != domain.PrincipalStatusActive {
		return repository.ErrInactiveHumanIdentity
	}
	if actor.Origin == domain.AuditOriginBootstrap && user.GlobalRole != domain.GlobalRoleAdmin {
		return repository.ErrOIDCApprovalConflict
	}
	if _, bound := r.bindings[id]; bound {
		return repository.ErrOIDCAlreadyBound
	}
	if r.revokedApprovals[id] && actor.Origin == domain.AuditOriginBootstrap {
		return repository.ErrOIDCApprovalRevoked
	}
	if (exists && current != *approval) || r.registrations[approval.RegistrationID].OIDCAuthority != approval.OIDCAuthority {
		return repository.ErrOIDCApprovalConflict
	}
	if approval.Method == domain.OIDCExactSubject {
		for _, binding := range r.bindings {
			if binding == [2]string{approval.Issuer, approval.Subject} {
				return repository.ErrOIDCApprovalConflict
			}
		}
		for otherID, other := range r.approvals {
			if otherID != id && other == *approval {
				return repository.ErrOIDCApprovalConflict
			}
		}
	}
	r.approvals[id] = *approval
	delete(r.revokedApprovals, id)
	return nil
}

func (r *UserRepository) GetByID(_ context.Context, id string) (domain.User, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	user, ok := r.users[id]
	if !ok {
		return domain.User{}, repository.ErrUserNotFound
	}
	return user, nil
}

func (r *UserRepository) GetByEmail(_ context.Context, email string) (domain.User, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	for _, user := range r.users {
		if strings.EqualFold(user.Email, email) {
			return user, nil
		}
	}
	return domain.User{}, repository.ErrUserNotFound
}

func (r *UserRepository) List(_ context.Context) ([]domain.User, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]domain.User, 0, len(r.users))
	for _, user := range r.users {
		out = append(out, user)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func (r *UserRepository) Update(_ context.Context, id string, patch repository.UserPatch) (domain.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	user, ok := r.users[id]
	if !ok {
		return domain.User{}, repository.ErrUserNotFound
	}
	if patch.RequireActive && user.PrincipalStatus != domain.PrincipalStatusActive {
		return domain.User{}, repository.ErrInactiveHumanIdentity
	}
	if patch.ExpectedEmail != nil && user.Email != *patch.ExpectedEmail {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	if patch.SetDisplayName {
		user.DisplayName = patch.DisplayName
	}
	if patch.GlobalRole != nil {
		if isActiveHumanAdministrator(user) && *patch.GlobalRole == domain.GlobalRoleUser && !r.hasOtherActiveHumanAdministratorLocked(id) {
			return domain.User{}, repository.ErrLastActiveHumanAdministrator
		}
		user.GlobalRole = *patch.GlobalRole
	}
	if !user.HasValidHumanPrincipal() {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	user.UpdatedAt = patch.UpdatedAt
	r.users[user.ID] = user
	return user, nil
}

func (r *UserRepository) CreateAudited(ctx context.Context, user domain.User, _ domain.AuditActor) (domain.User, error) {
	return r.Create(ctx, user)
}

func (r *UserRepository) SetHumanStatus(_ context.Context, id string, status domain.PrincipalStatus, _ domain.AuditActor, now time.Time) (domain.User, error) {
	if status != domain.PrincipalStatusActive && status != domain.PrincipalStatusInactive {
		return domain.User{}, repository.ErrInvalidHumanIdentity
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	user, ok := r.users[id]
	if !ok {
		return domain.User{}, repository.ErrUserNotFound
	}
	if user.PrincipalStatus == status {
		return user, nil
	}
	if status == domain.PrincipalStatusInactive {
		if isActiveHumanAdministrator(user) && !r.hasOtherActiveHumanAdministratorLocked(id) {
			return domain.User{}, repository.ErrLastActiveHumanAdministrator
		}
		user.AuthGeneration++
		for _, tokens := range r.apiTokenRepos {
			tokens.revokeForUser(user.ID, now.UTC())
		}
		if r.notificationLedger != nil {
			r.notificationLedger.mu.Lock()
			defer r.notificationLedger.mu.Unlock()
			r.notificationLedger.suppressPrivateDeliveriesLocked(user.ID, now)
		}
	}
	user.PrincipalStatus = status
	user.UpdatedAt = now
	r.users[id] = user
	return user, nil
}

func isActiveHumanAdministrator(user domain.User) bool {
	return user.HasValidHumanPrincipal() && user.GlobalRole == domain.GlobalRoleAdmin && user.PrincipalStatus == domain.PrincipalStatusActive
}

func (r *UserRepository) hasOtherActiveHumanAdministratorLocked(id string) bool {
	for otherID, user := range r.users {
		if otherID != id && isActiveHumanAdministrator(user) {
			return true
		}
	}
	return false
}

func (r *UserRepository) emailExistsLocked(email string, excludeID string) bool {
	for id, user := range r.users {
		if id == excludeID {
			continue
		}
		if strings.EqualFold(user.Email, email) {
			return true
		}
	}
	return false
}

type ProjectMembershipRepository struct {
	mu          sync.RWMutex
	memberships map[string]domain.ProjectMembership
	projects    repository.ProjectRepository
	users       repository.UserRepository
}

func NewProjectMembershipRepository(projects repository.ProjectRepository, users repository.UserRepository) *ProjectMembershipRepository {
	return &ProjectMembershipRepository{
		memberships: map[string]domain.ProjectMembership{},
		projects:    projects,
		users:       users,
	}
}

func (r *ProjectMembershipRepository) Upsert(ctx context.Context, membership domain.ProjectMembership, _ ...domain.AuditActor) (domain.ProjectMembership, error) {
	if r.projects != nil {
		if _, err := r.projects.GetByID(ctx, membership.ProjectID); err != nil {
			return domain.ProjectMembership{}, err
		}
	}
	if r.users != nil {
		var user domain.User
		var err error
		if local, ok := r.users.(*UserRepository); ok {
			local.mu.RLock()
			defer local.mu.RUnlock()
			user = local.users[membership.PrincipalID]
		} else {
			user, err = r.users.GetByID(ctx, membership.PrincipalID)
		}
		if err != nil {
			return domain.ProjectMembership{}, err
		}
		if !user.HasValidHumanPrincipal() || user.ID != membership.PrincipalID {
			return domain.ProjectMembership{}, repository.ErrUserNotFound
		}
		if user.PrincipalStatus != domain.PrincipalStatusActive {
			return domain.ProjectMembership{}, repository.ErrInactiveHumanIdentity
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	key := membershipKey(membership.ProjectID, membership.PrincipalID)
	if current, ok := r.memberships[key]; ok {
		membership.CreatedAt = current.CreatedAt
	}
	r.memberships[key] = membership
	return membership, nil
}

func (r *ProjectMembershipRepository) Get(_ context.Context, projectID string, principalID string) (domain.ProjectMembership, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	membership, ok := r.memberships[membershipKey(projectID, principalID)]
	if !ok {
		return domain.ProjectMembership{}, repository.ErrProjectMembershipNotFound
	}
	return membership, nil
}

func (r *ProjectMembershipRepository) ListByPrincipalID(_ context.Context, principalID string) ([]domain.ProjectMembership, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	memberships := make([]domain.ProjectMembership, 0)
	for _, membership := range r.memberships {
		if membership.PrincipalID == principalID {
			memberships = append(memberships, membership)
		}
	}
	sort.Slice(memberships, func(i, j int) bool {
		if memberships[i].ProjectID == memberships[j].ProjectID {
			return memberships[i].CreatedAt.Before(memberships[j].CreatedAt)
		}
		return memberships[i].ProjectID < memberships[j].ProjectID
	})
	return memberships, nil
}

func (r *ProjectMembershipRepository) ListByProjectID(ctx context.Context, projectID string) ([]domain.ProjectMembershipWithUser, error) {
	if r.projects != nil {
		if _, err := r.projects.GetByID(ctx, projectID); err != nil {
			return nil, err
		}
	}

	r.mu.RLock()
	memberships := make([]domain.ProjectMembership, 0)
	for _, membership := range r.memberships {
		if membership.ProjectID == projectID {
			memberships = append(memberships, membership)
		}
	}
	r.mu.RUnlock()

	out := make([]domain.ProjectMembershipWithUser, 0, len(memberships))
	for _, membership := range memberships {
		user, err := r.users.GetByID(ctx, membership.PrincipalID)
		if err != nil {
			return nil, err
		}
		out = append(out, domain.ProjectMembershipWithUser{
			ProjectMembership: membership,
			Email:             user.Email,
			DisplayName:       user.DisplayName,
			PrincipalStatus:   user.PrincipalStatus,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Email == out[j].Email {
			return out[i].PrincipalID < out[j].PrincipalID
		}
		return out[i].Email < out[j].Email
	})
	return out, nil
}

func (r *ProjectMembershipRepository) Delete(_ context.Context, projectID string, principalID string, _ ...domain.AuditActor) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := membershipKey(projectID, principalID)
	if _, ok := r.memberships[key]; !ok {
		return repository.ErrProjectMembershipNotFound
	}
	delete(r.memberships, key)
	return nil
}

func membershipKey(projectID string, principalID string) string {
	return projectID + ":" + principalID
}
