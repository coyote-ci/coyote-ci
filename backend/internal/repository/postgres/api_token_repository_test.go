package postgres

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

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
	userID, tokenID := uuid.NewString(), uuid.NewString()
	actor := domain.AuditActor{PrincipalID: userID, RequestID: uuid.NewString()}
	broken := domain.AuditActor{PrincipalID: userID}
	if _, createErr := users.Create(ctx, domain.User{ID: userID, Email: userID + "@example.test", GlobalRole: domain.GlobalRoleUser, CreatedAt: now, UpdatedAt: now}); createErr != nil {
		t.Fatal(createErr)
	}
	t.Cleanup(func() {
		if deleteErr := users.Delete(context.Background(), userID, nil); deleteErr != nil && !errors.Is(deleteErr, repository.ErrUserNotFound) {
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
	requirePrincipalSQLState(t, issueErr, "23514")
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
	requirePrincipalSQLState(t, repo.RevokeAudited(ctx, userID, tokenID, now.Add(time.Second), broken), "23514")
	if persisted, lookupErr := repo.GetByHash(ctx, token.TokenHash); lookupErr != nil || persisted.RevokedAt != nil {
		t.Fatal("failed audit must roll back revocation")
	}
	completed := make(chan error, 2)
	for range 2 {
		go func() { completed <- repo.RevokeAudited(ctx, userID, tokenID, now.Add(time.Second), actor) }()
	}
	for range 2 {
		if revokeErr := <-completed; revokeErr != nil {
			t.Fatal(revokeErr)
		}
	}
	if deleteErr := users.Delete(ctx, userID, nil); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if _, lookupErr := repo.GetByHash(ctx, token.TokenHash); !errors.Is(lookupErr, repository.ErrAPITokenNotFound) {
		t.Fatal("owner deletion must cascade to token")
	}
	var issuedCount, revokedCount, total int
	if lookupErr := db.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE operation='human_pat.issue' AND metadata='{"scopes":["artifact:read","build:cancel","build:logs","build:read","build:run","channel:promote","project:read","version:assign"]}'::jsonb),
		COUNT(*) FILTER (WHERE operation='human_pat.revoke' AND metadata='{}'::jsonb), COUNT(*)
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
	}{
		{name: "success"},
		{
			name:      "missing user",
			queryErr:  &pgconn.PgError{ConstraintName: "api_tokens_user_id_fkey"},
			expectErr: repository.ErrUserNotFound,
		},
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

			expect := mock.ExpectQuery("INSERT INTO api_tokens").
				WithArgs(token.ID, token.UserID, token.Name, `["build:read","build:logs"]`, token.TokenHash, token.TokenPrefix, token.ExpiresAt, token.LastUsedAt, token.RevokedAt, token.CreatedAt, token.UpdatedAt)
			if tc.queryErr != nil {
				expect.WillReturnError(tc.queryErr)
			} else {
				expect.WillReturnRows(apiTokenRows().AddRow(token.ID, token.UserID, token.Name, []byte(`["build:read","build:logs"]`), token.TokenHash, token.TokenPrefix, expiresAt, lastUsedAt, revokedAt, now, now))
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
