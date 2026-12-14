package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/authorization"
	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/google/uuid"
)

var ErrInvalidAuditQuery = errors.New("invalid audit query")
var ErrAuditReadsUnavailable = errors.New("audit reads unavailable")
var auditAction = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,99}$`)

type AuditService struct {
	reader     repository.AuditEventReader
	authorizer authorization.Authorizer
	cursorKey  []byte
}

func DeriveAuditCursorKey(secret string) ([]byte, error) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return nil, errors.New("a shared session secret is required for audit cursors")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("coyote.audit.cursor.key.v1"))
	return mac.Sum(nil), nil
}

func NewAuditService(reader repository.AuditEventReader, authorizer authorization.Authorizer, cursorKey []byte) (*AuditService, error) {
	if reader == nil || len(cursorKey) < 32 {
		return nil, ErrInvalidAuditQuery
	}
	return &AuditService{reader: reader, authorizer: authorizer, cursorKey: append([]byte(nil), cursorKey...)}, nil
}

func NewUnavailableAuditService(authorizer authorization.Authorizer) *AuditService {
	return &AuditService{authorizer: authorizer}
}

type AuditListOptions struct {
	Filters repository.AuditFilters
	Limit   int
	Cursor  string
}

type AuditPage[Record any] struct {
	Records    []Record
	NextCursor string
}

type auditCursorScope struct {
	Audience    domain.AuditAudience
	ProjectID   string
	PrincipalID string
	Filters     repository.AuditFilters
}

func (s *AuditService) ListSystem(ctx context.Context, principal authorization.Principal, origin domain.AuditOrigin, options AuditListOptions) (AuditPage[repository.SystemAuditRecord], error) {
	if !s.interactive(principal, origin) || !principal.IsGlobalAdmin() {
		return AuditPage[repository.SystemAuditRecord]{}, authorization.ErrForbidden
	}
	scope := auditCursorScope{Audience: domain.AuditAudienceSystem, PrincipalID: principal.ID}
	return auditPage(s, scope, options, func(query repository.AuditQuery) ([]repository.SystemAuditRecord, error) {
		return s.reader.ListSystem(ctx, query)
	}, func(record repository.SystemAuditRecord) repository.AuditPosition { return record.AuditPosition })
}

func (s *AuditService) ListProject(ctx context.Context, principal authorization.Principal, origin domain.AuditOrigin, projectID string, options AuditListOptions) (AuditPage[repository.ProjectAuditRecord], error) {
	if !s.interactive(principal, origin) {
		return AuditPage[repository.ProjectAuditRecord]{}, authorization.ErrForbidden
	}
	if !canonicalAuditUUID(projectID) {
		return AuditPage[repository.ProjectAuditRecord]{}, ErrInvalidAuditQuery
	}
	if err := s.authorizer.RequireProjectRole(ctx, principal, projectID, domain.ProjectMemberRoleOwner); err != nil {
		return AuditPage[repository.ProjectAuditRecord]{}, err
	}
	scope := auditCursorScope{Audience: domain.AuditAudienceProject, PrincipalID: principal.ID, ProjectID: projectID}
	return auditPage(s, scope, options, func(query repository.AuditQuery) ([]repository.ProjectAuditRecord, error) {
		return s.reader.ListProject(ctx, projectID, query)
	}, func(record repository.ProjectAuditRecord) repository.AuditPosition { return record.AuditPosition })
}

func (s *AuditService) interactive(principal authorization.Principal, origin domain.AuditOrigin) bool {
	return !s.authorizer.AuthDisabled && principal.Kind == authorization.PrincipalKindHuman && principal.APIToken == nil &&
		canonicalAuditUUID(principal.ID) && (origin == domain.AuditOriginOIDC || origin == domain.AuditOriginTrustedHeader)
}

func canonicalAuditUUID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed != uuid.Nil && parsed.String() == value
}

func auditPage[Record any](s *AuditService, scope auditCursorScope, options AuditListOptions,
	list func(repository.AuditQuery) ([]Record, error), position func(Record) repository.AuditPosition) (AuditPage[Record], error) {
	var result AuditPage[Record]
	if len(s.cursorKey) == 0 {
		return result, ErrAuditReadsUnavailable
	}
	filters := options.Filters
	filters.From, filters.Until = filters.From.UTC(), filters.Until.UTC()
	if (filters.Operation != "" && !auditAction.MatchString(string(filters.Operation))) ||
		(filters.Outcome != "" && filters.Outcome != "success" && filters.Outcome != "denied" && filters.Outcome != "failure") ||
		(filters.ActorID != "" && !canonicalAuditUUID(filters.ActorID)) || (filters.TargetID != "" && !canonicalAuditUUID(filters.TargetID)) ||
		!validAuditTime(filters.From) || !validAuditTime(filters.Until) ||
		(!filters.From.IsZero() && !filters.Until.IsZero() && !filters.From.Before(filters.Until)) || options.Limit < 0 || options.Limit > 100 {
		return result, ErrInvalidAuditQuery
	}
	limit := options.Limit
	if limit == 0 {
		limit = 50
	}
	scope.Filters = filters
	var after repository.AuditPosition
	if options.Cursor != "" {
		var err error
		after, err = s.decodeCursor(scope, options.Cursor)
		if err != nil {
			return result, err
		}
	}
	records, err := list(repository.AuditQuery{Filters: filters, After: after, Limit: limit + 1})
	if err != nil {
		return result, err
	}
	if len(records) > limit {
		records = records[:limit]
		result.NextCursor, err = s.encodeCursor(scope, position(records[limit-1]))
		if err != nil {
			return AuditPage[Record]{}, err
		}
	}
	result.Records = records
	return result, nil
}

func validAuditTime(value time.Time) bool {
	return value.IsZero() || (value.Year() >= 1 && value.Year() <= 9999)
}

func (s *AuditService) cursorMAC(scope auditCursorScope, payload []byte) ([]byte, error) {
	bound, err := json.Marshal(scope)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, s.cursorKey)
	mac.Write([]byte("coyote.audit.cursor.v1\x00"))
	mac.Write(bound)
	mac.Write([]byte{0})
	mac.Write(payload)
	return mac.Sum(nil), nil
}

func (s *AuditService) encodeCursor(scope auditCursorScope, position repository.AuditPosition) (string, error) {
	position.OccurredAt = position.OccurredAt.UTC()
	payload, err := json.Marshal(position)
	if err != nil {
		return "", err
	}
	signature, err := s.cursorMAC(scope, payload)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func (s *AuditService) decodeCursor(scope auditCursorScope, cursor string) (repository.AuditPosition, error) {
	var position repository.AuditPosition
	if len(cursor) > 512 {
		return position, ErrInvalidAuditQuery
	}
	payloadPart, signaturePart, ok := strings.Cut(cursor, ".")
	if !ok {
		return position, ErrInvalidAuditQuery
	}
	payload, payloadErr := base64.RawURLEncoding.Strict().DecodeString(payloadPart)
	signature, signatureErr := base64.RawURLEncoding.Strict().DecodeString(signaturePart)
	if payloadErr != nil || signatureErr != nil {
		return position, ErrInvalidAuditQuery
	}
	expected, err := s.cursorMAC(scope, payload)
	if err != nil || !hmac.Equal(expected, signature) || json.Unmarshal(payload, &position) != nil ||
		position.OccurredAt.IsZero() || !validAuditTime(position.OccurredAt) || !canonicalAuditUUID(position.ID) {
		return repository.AuditPosition{}, ErrInvalidAuditQuery
	}
	return position, nil
}
