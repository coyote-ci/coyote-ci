package postgres

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

var apiTokenMockColumns = []string{"id", "user_id", "name", "scopes", "token_hash", "token_prefix", "expires_at", "last_used_at", "revoked_at", "created_at", "updated_at"}

func TestAPITokenAuditedLifecyclePostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	users := NewUserRepository(db)
	repo := NewAPITokenRepository(db)
	now := time.Now().UTC().Truncate(time.Microsecond)
	userID, tokenID := "a"+uuid.NewString()[1:], "a"+uuid.NewString()[1:]
	actor := domain.HumanAuditActor(userID, domain.AuditOriginOIDC, uuid.NewString())
	broken := domain.AuditActor{PrincipalID: userID}
	if _, createErr := users.Create(ctx, domain.User{ID: userID, Email: userID + "@example.test", GlobalRole: domain.GlobalRoleUser, CreatedAt: now, UpdatedAt: now}); createErr != nil {
		t.Fatal(createErr)
	}
	t.Cleanup(func() {
		if _, deleteErr := db.Exec(`DELETE FROM principals WHERE id=$1`, userID); deleteErr != nil {
			t.Error(deleteErr)
		}
		if _, cleanupErr := db.Exec(`DELETE FROM audit_events WHERE target_principal_id=$1`, userID); cleanupErr != nil {
			t.Error(cleanupErr)
		}
	})
	plaintext := service.APITokenPrefix + tokenID
	token := domain.APIToken{ID: tokenID, UserID: userID, Name: "audit fixture", Scopes: domain.APITokenScopes(),
		TokenHash: service.HashAPIToken(plaintext), TokenPrefix: "fixture", CreatedAt: now, UpdatedAt: now}
	_, issueErr := repo.CreateAudited(ctx, token, broken)
	requireInvalidAuditEvent(t, issueErr)
	if _, lookupErr := repo.GetByHash(ctx, token.TokenHash); !errors.Is(lookupErr, repository.ErrAPITokenNotFound) {
		t.Fatal("failed audit must roll back issuance")
	}
	if _, createErr := repo.CreateAudited(ctx, token, actor); createErr != nil {
		t.Fatal(createErr)
	}
	tokens := service.NewAPITokenService(repo, users)
	for _, test := range []struct {
		stored string
		want   []domain.APITokenScope
		valid  bool
	}{
		{stored: `[]`, valid: true},
		{stored: `["build:run","build:read"]`, valid: true, want: []domain.APITokenScope{domain.APITokenScopeBuildRun, domain.APITokenScopeBuildRead}},
		{stored: `["build:read","unknown"]`},
		{stored: `[" build:read "]`},
		{stored: `[""]`},
		{stored: `null`},
	} {
		if _, updateErr := db.ExecContext(ctx, `UPDATE api_tokens SET scopes=$2::jsonb WHERE id=$1`, tokenID, test.stored); updateErr != nil {
			t.Fatal(updateErr)
		}
		authenticated, authErr := tokens.AuthenticateAPIToken(ctx, plaintext)
		if test.valid {
			if authErr != nil || !slices.Equal(authenticated.Token.Scopes, test.want) {
				t.Fatalf("recognized legacy set was changed: %v", authErr)
			}
		} else if !errors.Is(authErr, service.ErrAPITokenScopesInvalid) {
			t.Fatalf("malformed stored scopes did not fail closed: %v", authErr)
		}
	}
	if _, updateErr := db.ExecContext(ctx, `UPDATE api_tokens SET scopes='["build:read"]'::jsonb WHERE id=$1`, tokenID); updateErr != nil {
		t.Fatal(updateErr)
	}
	if _, updateErr := db.ExecContext(ctx, `UPDATE principals SET global_role='admin' WHERE id=$1`, userID); updateErr != nil {
		t.Fatal(updateErr)
	}
	if authenticated, authErr := tokens.AuthenticateAPIToken(ctx, plaintext); authErr != nil || authenticated.User.GlobalRole != domain.GlobalRoleAdmin {
		t.Fatalf("PAT did not project the current owner role: %v", authErr)
	}
	if _, updateErr := db.ExecContext(ctx, `UPDATE api_tokens SET expires_at=now()-interval '1 second' WHERE id=$1`, tokenID); updateErr != nil {
		t.Fatal(updateErr)
	}
	if _, authErr := tokens.AuthenticateAPIToken(ctx, plaintext); !errors.Is(authErr, service.ErrAPITokenExpired) {
		t.Fatalf("expired persisted token: %v", authErr)
	}
	if _, updateErr := db.ExecContext(ctx, `UPDATE api_tokens SET expires_at=NULL WHERE id=$1`, tokenID); updateErr != nil {
		t.Fatal(updateErr)
	}
	if _, updateErr := db.ExecContext(ctx, `UPDATE principals SET global_role='user' WHERE id=$1`, userID); updateErr != nil {
		t.Fatal(updateErr)
	}
	requireInvalidAuditEvent(t, repo.RevokeAudited(ctx, userID, tokenID, now.Add(time.Second), broken))
	if persisted, lookupErr := repo.GetByHash(ctx, token.TokenHash); lookupErr != nil || persisted.RevokedAt != nil {
		t.Fatal("failed audit must roll back revocation")
	}
	completed := make(chan error, 2)
	uppercaseUserID, uppercaseTokenID := strings.ToUpper(userID), strings.ToUpper(tokenID)
	for range 2 {
		go func() {
			completed <- repo.RevokeAudited(ctx, uppercaseUserID, uppercaseTokenID, now.Add(time.Second), actor)
		}()
	}
	for range 2 {
		if revokeErr := <-completed; revokeErr != nil {
			t.Fatal(revokeErr)
		}
	}
	if _, authErr := tokens.AuthenticateAPIToken(ctx, plaintext); !errors.Is(authErr, service.ErrAPITokenRevoked) {
		t.Fatalf("revoked persisted token: %v", authErr)
	}
	if _, deleteErr := db.ExecContext(ctx, `DELETE FROM principals WHERE id=$1`, userID); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if _, lookupErr := repo.GetByHash(ctx, token.TokenHash); !errors.Is(lookupErr, repository.ErrAPITokenNotFound) {
		t.Fatal("owner deletion must cascade to token")
	}
	if _, authErr := tokens.AuthenticateAPIToken(ctx, plaintext); !errors.Is(authErr, service.ErrAPITokenInvalid) {
		t.Fatalf("deleted owner left an authenticating credential: %v", authErr)
	}
	var issuedCount, revokedCount, total int
	if lookupErr := db.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE operation='human_pat.issue' AND metadata='{"scopes":["artifact:read","build:cancel","build:logs","build:read","build:run","channel:promote","project:read","version:assign"]}'::jsonb),
		COUNT(*) FILTER (WHERE operation='human_pat.revoke' AND target_id=$2 AND metadata='{}'::jsonb), COUNT(*)
		FROM audit_events WHERE actor_principal_id=$1 AND target_principal_id=$1 AND credential_id=$2 AND request_id=$3 AND outcome='success'`,
		userID, tokenID, actor.RequestID).Scan(&issuedCount, &revokedCount, &total); lookupErr != nil || issuedCount != 1 || revokedCount != 1 || total != 2 {
		t.Fatalf("expected one surviving event per operation, got issue=%d revoke=%d total=%d: %v", issuedCount, revokedCount, total, lookupErr)
	}
}

func TestNewAPITokenRepository(t *testing.T) {
	repo := NewAPITokenRepository(&sql.DB{})
	if repo == nil {
		t.Fatal("expected repository, got nil")
		return
	}
	if repo.db == nil {
		t.Fatal("expected db to be set")
	}
}

func TestAPITokenIssuanceLocksPrincipalPostgres(t *testing.T) {
	for _, audited := range []bool{false, true} {
		name := "plain"
		if audited {
			name = "audited"
		}
		t.Run(name, func(t *testing.T) {
			db, ctx := principalTestDB(t)
			owner := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
			issuer, issuerPID := administratorTestConnection(t, ctx)
			if _, isolationErr := issuer.ExecContext(ctx, `SET default_transaction_isolation TO 'read committed'`); isolationErr != nil {
				t.Fatal(isolationErr)
			}
			mutator, mutatorPID := humanAuthTestConnection(t, ctx)
			blocker, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback() }()
			var blockerPID int
			if readErr := blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); readErr != nil {
				t.Fatal(readErr)
			}
			if _, lockErr := blocker.ExecContext(ctx, `LOCK TABLE audit_events IN SHARE MODE`); lockErr != nil {
				t.Fatal(lockErr)
			}
			now := time.Now().UTC()
			disabled := make(chan error, 1)
			go func() {
				_, disableErr := NewUserRepository(mutator).SetHumanStatus(ctx, owner.ID, domain.PrincipalStatusInactive,
					domain.HumanAuditActor(owner.ID, domain.AuditOriginOIDC, uuid.NewString()), now)
				disabled <- disableErr
			}()
			waitForHumanAuthBlock(t, ctx, db, mutatorPID, blockerPID)
			tokenID := uuid.NewString()
			token := domain.APIToken{ID: tokenID, UserID: owner.ID, Name: "lock fixture", Scopes: domain.APITokenScopes(),
				TokenHash: service.HashAPIToken(tokenID), TokenPrefix: "fixture", CreatedAt: now, UpdatedAt: now}
			result := make(chan error, 1)
			go func() {
				repo := NewAPITokenRepository(issuer)
				var issueErr error
				if audited {
					_, issueErr = repo.CreateAudited(ctx, token, domain.HumanAuditActor(owner.ID, domain.AuditOriginOIDC, uuid.NewString()))
				} else {
					_, issueErr = repo.Create(ctx, token)
				}
				result <- issueErr
			}()
			poll := time.NewTicker(10 * time.Millisecond)
			defer poll.Stop()
			for {
				var waiting bool
				if readErr := db.QueryRowContext(ctx, `SELECT $2::int = ANY(pg_blocking_pids($1))`, issuerPID, mutatorPID).Scan(&waiting); readErr != nil {
					t.Fatal(readErr)
				}
				if waiting {
					break
				}
				select {
				case issueErr := <-result:
					t.Fatalf("issuance did not wait for the principal: %v", issueErr)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-poll.C:
				}
			}
			if commitErr := blocker.Commit(); commitErr != nil {
				t.Fatal(commitErr)
			}
			if disableErr := <-disabled; disableErr != nil {
				t.Fatal(disableErr)
			}
			if issueErr := <-result; !errors.Is(issueErr, repository.ErrInactiveHumanIdentity) {
				t.Fatalf("issuance did not see the committed inactive owner: %v", issueErr)
			}
			if _, readErr := NewAPITokenRepository(db).GetByHash(ctx, token.TokenHash); !errors.Is(readErr, repository.ErrAPITokenNotFound) {
				t.Fatalf("inactive issuance persisted a token: %v", readErr)
			}
		})
	}
}

func TestAPITokenIssuanceBeforeDeactivationPostgres(t *testing.T) {
	for _, audited := range []bool{false, true} {
		name := "plain"
		if audited {
			name = "audited"
		}
		t.Run(name, func(t *testing.T) {
			db, ctx := principalTestDB(t)
			owner := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
			issuer, issuerPID := humanAuthTestConnection(t, ctx)
			mutator, mutatorPID := humanAuthTestConnection(t, ctx)
			gate, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gate.Rollback() }()
			var gatePID int
			if readErr := gate.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&gatePID); readErr != nil {
				t.Fatal(readErr)
			}
			if _, lockErr := gate.ExecContext(ctx, `LOCK TABLE api_tokens IN SHARE MODE`); lockErr != nil {
				t.Fatal(lockErr)
			}
			id, now := uuid.NewString(), time.Now().UTC()
			plaintext := service.APITokenPrefix + id
			token := domain.APIToken{ID: id, UserID: owner.ID, Name: "lock fixture", Scopes: domain.APITokenScopes(),
				TokenHash: service.HashAPIToken(plaintext), TokenPrefix: "fixture", CreatedAt: now, UpdatedAt: now}
			issued := make(chan error, 1)
			go func() {
				repo := NewAPITokenRepository(issuer)
				if audited {
					_, issueErr := repo.CreateAudited(ctx, token, domain.HumanAuditActor(owner.ID, domain.AuditOriginOIDC, uuid.NewString()))
					issued <- issueErr
					return
				}
				_, issueErr := repo.Create(ctx, token)
				issued <- issueErr
			}()
			waitForHumanAuthBlock(t, ctx, db, issuerPID, gatePID)
			deactivated := make(chan error, 1)
			go func() {
				_, mutationErr := NewUserRepository(mutator).SetHumanStatus(ctx, owner.ID, domain.PrincipalStatusInactive,
					domain.HumanAuditActor(owner.ID, domain.AuditOriginOIDC, uuid.NewString()), now)
				deactivated <- mutationErr
			}()
			waitForHumanAuthBlock(t, ctx, db, mutatorPID, issuerPID)
			if commitErr := gate.Commit(); commitErr != nil {
				t.Fatal(commitErr)
			}
			if issueErr := <-issued; issueErr != nil {
				t.Fatal(issueErr)
			}
			if mutationErr := <-deactivated; mutationErr != nil {
				t.Fatal(mutationErr)
			}
			repo := NewAPITokenRepository(db)
			stored, human, readErr := repo.GetByHashWithOwner(ctx, token.TokenHash)
			if readErr != nil || stored.ID != id || stored.RevokedAt == nil || human.ID != owner.ID || human.PrincipalStatus != domain.PrincipalStatusInactive {
				t.Fatalf("unexpected persisted token/owner snapshot: %v", readErr)
			}
			if _, authErr := service.NewAPITokenService(repo, NewUserRepository(db)).AuthenticateAPIToken(ctx, plaintext); !errors.Is(authErr, service.ErrAPITokenRevoked) {
				t.Fatalf("inactive owner authenticated: %v", authErr)
			}
		})
	}
}

func TestAPITokenRepository_Create(t *testing.T) {
	now := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	expiresAt := now.Add(time.Hour)
	lastUsedAt := now.Add(2 * time.Hour)
	revokedAt := now.Add(3 * time.Hour)
	insertErr := errors.New("insert failed")

	tests := []struct {
		name      string
		queryErr  error
		expectErr error
		inactive  bool
	}{
		{name: "success"},
		{
			name:      "missing user",
			expectErr: repository.ErrUserNotFound,
		},
		{name: "inactive user", inactive: true, expectErr: repository.ErrInactiveHumanIdentity},
		{
			name:      "query error",
			queryErr:  insertErr,
			expectErr: insertErr,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("failed to create sqlmock: %v", err)
			}
			repo := NewAPITokenRepository(db)
			token := domain.APIToken{
				ID:          "token-1",
				UserID:      "user-1",
				Name:        "cli",
				Scopes:      []domain.APITokenScope{domain.APITokenScopeBuildRead, domain.APITokenScopeBuildLogs},
				TokenHash:   "hash-1",
				TokenPrefix: "coyote_pat_12345678",
				ExpiresAt:   &expiresAt,
				LastUsedAt:  &lastUsedAt,
				RevokedAt:   &revokedAt,
				CreatedAt:   now,
				UpdatedAt:   now,
			}

			mock.ExpectBegin()
			ownerRows := sqlmock.NewRows([]string{"id", "global_role", "status"})
			if tc.inactive {
				ownerRows.AddRow(token.UserID, "user", "inactive")
			} else if !errors.Is(tc.expectErr, repository.ErrUserNotFound) {
				ownerRows.AddRow(token.UserID, "user", "active")
			}
			mock.ExpectQuery("FOR UPDATE OF p").WithArgs(token.UserID).WillReturnRows(ownerRows)
			if tc.expectErr != nil && tc.queryErr == nil {
				mock.ExpectRollback()
			} else {
				mock.ExpectQuery("SELECT EXISTS .*local_auth_recovery").WithArgs(token.UserID).
					WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
				expect := mock.ExpectQuery("INSERT INTO api_tokens").
					WithArgs(token.ID, token.UserID, token.Name, `["build:read","build:logs"]`, token.TokenHash, token.TokenPrefix, token.ExpiresAt, token.LastUsedAt, token.RevokedAt, token.CreatedAt, token.UpdatedAt)
				if tc.queryErr != nil {
					expect.WillReturnError(tc.queryErr)
					mock.ExpectRollback()
				} else {
					expect.WillReturnRows(apiTokenRows().AddRow(token.ID, token.UserID, token.Name, []byte(`["build:read","build:logs"]`), token.TokenHash, token.TokenPrefix, expiresAt, lastUsedAt, revokedAt, now, now))
					mock.ExpectCommit()
				}
			}

			created, err := repo.Create(context.Background(), token)
			if tc.expectErr != nil {
				if !errors.Is(err, tc.expectErr) {
					t.Fatalf("expected error %v, got %v", tc.expectErr, err)
				}
			} else if err != nil {
				t.Fatalf("expected no error, got %v", err)
			} else if created.ID != token.ID || created.ExpiresAt == nil || created.LastUsedAt == nil || created.RevokedAt == nil {
				t.Fatalf("unexpected created token: %+v", created)
			} else if !slices.Equal(created.Scopes, token.Scopes) {
				t.Fatalf("expected persisted scopes, got %+v", created.Scopes)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sql expectations: %v", err)
			}
		})
	}
}

func TestAPITokenRepository_ListByUserID(t *testing.T) {
	now := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	expiresAt := now.Add(time.Hour)

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	repo := NewAPITokenRepository(db)
	mock.ExpectQuery("SELECT id, user_id, name, scopes, token_hash, token_prefix").
		WithArgs("user-1").
		WillReturnRows(apiTokenRows().
			AddRow("token-1", "user-1", "cli", []byte(`["build:read"]`), "hash-1", "coyote_pat_12345678", expiresAt, nil, nil, now, now).
			AddRow("token-2", "user-1", "release", []byte(`[]`), "hash-2", "coyote_pat_87654321", nil, nil, nil, now.Add(time.Minute), now.Add(time.Minute)))

	tokens, err := repo.ListByUserID(context.Background(), "user-1")
	if err != nil {
		t.Fatalf("ListByUserID failed: %v", err)
	}
	if len(tokens) != 2 {
		t.Fatalf("expected 2 tokens, got %d", len(tokens))
	}
	if tokens[0].ExpiresAt == nil || tokens[1].ExpiresAt != nil {
		t.Fatalf("unexpected optional times: %+v", tokens)
	}
	if len(tokens[0].Scopes) != 1 || tokens[0].Scopes[0] != domain.APITokenScopeBuildRead {
		t.Fatalf("expected scopes on first token, got %+v", tokens[0].Scopes)
	}
	if len(tokens[1].Scopes) != 0 {
		t.Fatalf("expected empty scopes on second token, got %+v", tokens[1].Scopes)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestAPITokenRepository_ListByUserIDErrors(t *testing.T) {
	queryErr := errors.New("query failed")
	rowsErr := errors.New("rows failed")
	tests := []struct {
		name     string
		rows     *sqlmock.Rows
		queryErr error
	}{
		{name: "query error", queryErr: queryErr},
		{name: "scan error", rows: sqlmock.NewRows([]string{"id"}).AddRow("token-1")},
		{name: "rows error", rows: apiTokenRows().AddRow("token-1", "user-1", "cli", []byte(`[]`), "hash-1", "prefix", nil, nil, nil, time.Now().UTC(), time.Now().UTC()).RowError(0, rowsErr)},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("failed to create sqlmock: %v", err)
			}
			repo := NewAPITokenRepository(db)
			expect := mock.ExpectQuery("SELECT id, user_id, name, scopes, token_hash, token_prefix").WithArgs("user-1")
			if tc.queryErr != nil {
				expect.WillReturnError(tc.queryErr)
			} else {
				expect.WillReturnRows(tc.rows)
			}

			if _, err := repo.ListByUserID(context.Background(), "user-1"); err == nil {
				t.Fatal("expected error, got nil")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sql expectations: %v", err)
			}
		})
	}
}

func TestAPITokenRepository_GetByHash(t *testing.T) {
	now := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	queryErr := errors.New("query failed")
	tests := []struct {
		name      string
		queryErr  error
		expectErr error
	}{
		{name: "success"},
		{name: "not found", queryErr: sql.ErrNoRows, expectErr: repository.ErrAPITokenNotFound},
		{name: "query error", queryErr: queryErr, expectErr: queryErr},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("failed to create sqlmock: %v", err)
			}
			repo := NewAPITokenRepository(db)
			expect := mock.ExpectQuery("SELECT id, user_id, name, scopes, token_hash, token_prefix").WithArgs("hash-1")
			if tc.queryErr != nil {
				expect.WillReturnError(tc.queryErr)
			} else {
				expect.WillReturnRows(apiTokenRows().AddRow("token-1", "user-1", "cli", []byte(`["artifact:read"]`), "hash-1", "prefix", nil, nil, nil, now, now))
			}

			token, err := repo.GetByHash(context.Background(), "hash-1")
			if tc.expectErr != nil {
				if !errors.Is(err, tc.expectErr) {
					t.Fatalf("expected error %v, got %v", tc.expectErr, err)
				}
			} else if err != nil {
				t.Fatalf("expected no error, got %v", err)
			} else if token.ID != "token-1" {
				t.Fatalf("expected token-1, got %q", token.ID)
			} else if len(token.Scopes) != 1 || token.Scopes[0] != domain.APITokenScopeArtifactRead {
				t.Fatalf("expected artifact:read scope, got %+v", token.Scopes)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sql expectations: %v", err)
			}
		})
	}
}

func TestAPITokenRepository_RevokeByID(t *testing.T) {
	now := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	updateErr := errors.New("update failed")
	tests := []struct {
		name         string
		execErr      error
		rowsAffected int64
		expectErr    error
	}{
		{name: "success", rowsAffected: 1},
		{name: "exec error", execErr: updateErr, expectErr: updateErr},
		{name: "not found", rowsAffected: 0, expectErr: repository.ErrAPITokenNotFound},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("failed to create sqlmock: %v", err)
			}
			repo := NewAPITokenRepository(db)
			expect := mock.ExpectExec("UPDATE api_tokens").WithArgs("token-1", "user-1", now)
			if tc.execErr != nil {
				expect.WillReturnError(tc.execErr)
			} else {
				expect.WillReturnResult(sqlmock.NewResult(0, tc.rowsAffected))
			}

			err = repo.RevokeByID(context.Background(), "user-1", "token-1", now)
			if tc.expectErr != nil {
				if !errors.Is(err, tc.expectErr) {
					t.Fatalf("expected error %v, got %v", tc.expectErr, err)
				}
			} else if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sql expectations: %v", err)
			}
		})
	}
}

func TestAPITokenRepository_TouchLastUsed(t *testing.T) {
	now := time.Date(2026, 5, 12, 10, 0, 0, 0, time.UTC)
	updateErr := errors.New("update failed")
	tests := []struct {
		name         string
		execErr      error
		rowsAffected int64
		expectErr    error
	}{
		{name: "success", rowsAffected: 1},
		{name: "exec error", execErr: updateErr, expectErr: updateErr},
		{name: "not found", rowsAffected: 0, expectErr: repository.ErrAPITokenNotFound},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("failed to create sqlmock: %v", err)
			}
			repo := NewAPITokenRepository(db)
			expect := mock.ExpectExec("UPDATE api_tokens").WithArgs("token-1", now)
			if tc.execErr != nil {
				expect.WillReturnError(tc.execErr)
			} else {
				expect.WillReturnResult(sqlmock.NewResult(0, tc.rowsAffected))
			}

			err = repo.TouchLastUsed(context.Background(), "token-1", now)
			if tc.expectErr != nil {
				if !errors.Is(err, tc.expectErr) {
					t.Fatalf("expected error %v, got %v", tc.expectErr, err)
				}
			} else if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sql expectations: %v", err)
			}
		})
	}
}

func TestMarshalAPITokenScopes(t *testing.T) {
	raw, err := marshalAPITokenScopes([]domain.APITokenScope{domain.APITokenScopeBuildRead, domain.APITokenScopeBuildLogs})
	if err != nil {
		t.Fatalf("marshalAPITokenScopes returned error: %v", err)
	}
	if got, want := string(raw), `["build:read","build:logs"]`; got != want {
		t.Fatalf("expected %s, got %s", want, got)
	}
}

func TestUnmarshalAPITokenScopes(t *testing.T) {
	t.Run("empty raw returns empty scopes", func(t *testing.T) {
		scopes, err := unmarshalAPITokenScopes(nil)
		if err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		if len(scopes) != 0 {
			t.Fatalf("expected empty scopes, got %v", scopes)
		}
	})

	t.Run("invalid json returns error", func(t *testing.T) {
		if _, err := unmarshalAPITokenScopes([]byte("{")); err == nil {
			t.Fatal("expected invalid json error, got nil")
		}
	})

	t.Run("unknown scope returns sentinel error", func(t *testing.T) {
		if _, err := unmarshalAPITokenScopes([]byte(`["build:read","unknown"]`)); !errors.Is(err, domain.ErrUnknownAPITokenScope) {
			t.Fatalf("expected unknown scope error, got %v", err)
		}
	})
}

func apiTokenRows() *sqlmock.Rows {
	return sqlmock.NewRows(apiTokenMockColumns)
}
