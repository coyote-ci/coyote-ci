package postgres

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
	"github.com/coyote-ci/coyote-ci/backend/internal/service"
)

func TestMachineCredentialLifecyclePostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	accounts := NewServiceAccountRepository(db)
	independent := NewServiceAccountRepository(db)
	actor := domain.HumanAuditActor(uuid.NewString(), domain.AuditOriginOIDC, uuid.NewString())
	brokenAudit := domain.AuditActor{PrincipalID: actor.PrincipalID}
	accountID, unrelatedID := uuid.NewString(), uuid.NewString()
	t.Cleanup(func() {
		transaction, beginErr := db.Begin()
		if beginErr != nil {
			t.Error(beginErr)
			return
		}
		defer func() { _ = transaction.Rollback() }()
		for _, statement := range []string{
			`DELETE FROM audit_events WHERE target_principal_id IN ($1,$2)`,
			`DELETE FROM service_account_credentials WHERE service_account_id IN ($1,$2)`,
			`DELETE FROM service_accounts WHERE id IN ($1,$2)`,
			`DELETE FROM principals WHERE id IN ($1,$2)`,
		} {
			if _, cleanupErr := transaction.Exec(statement, accountID, unrelatedID); cleanupErr != nil {
				t.Error(cleanupErr)
				return
			}
		}
		if _, cleanupErr := transaction.Exec(`DELETE FROM principals WHERE id=$1`, actor.PrincipalID); cleanupErr != nil {
			t.Error(cleanupErr)
		}
		if commitErr := transaction.Commit(); commitErr != nil {
			t.Error(commitErr)
		}
	})
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, createErr := NewUserRepository(db).Create(ctx, domain.User{ID: actor.PrincipalID, Email: actor.PrincipalID + "@example.test", GlobalRole: domain.GlobalRoleAdmin, CreatedAt: now, UpdatedAt: now}); createErr != nil {
		t.Fatal(createErr)
	}
	for _, id := range []string{accountID, unrelatedID} {
		if _, createErr := accounts.Create(ctx, domain.ServiceAccount{ID: id, Slug: "machine-" + id, DisplayName: "Machine test", CreatedAt: now}, actor); createErr != nil {
			t.Fatal(createErr)
		}
	}
	assertCount := func(wanted int, query string, args ...any) {
		t.Helper()
		var actual int
		if readErr := db.QueryRowContext(ctx, query, args...).Scan(&actual); readErr != nil || actual != wanted {
			t.Fatalf("%s: count=%d want=%d: %v", query, actual, wanted, readErr)
		}
	}
	credentials := service.NewServiceAccountCredentialService(accounts, true, time.Hour, 2*time.Hour)
	reader := service.NewServiceAccountCredentialService(independent, true, time.Minute, time.Minute)
	scopes := []string{"build:read", "artifact:read"}
	if created, issueErr := credentials.Issue(ctx, accountID, "rolled back", scopes, nil, brokenAudit); issueErr == nil || created.Secret != "" {
		t.Fatalf("issue with rejected audit returned a result or no error")
	}
	assertCount(0, `SELECT count(*) FROM service_account_credentials WHERE service_account_id=$1`, accountID)
	var issued []service.CreatedServiceAccountCredential
	for _, name := range []string{"original", "rotation"} {
		created, issueErr := credentials.Issue(ctx, accountID, name, scopes, nil, actor)
		if issueErr != nil {
			t.Fatal(issueErr)
		}
		credential := created.Credential
		if !strings.HasPrefix(created.Secret, credential.DisplayPrefix) || !domain.ValidServiceAccountCredentialScopes(credential.Scopes) || credential.IssuedByPrincipalID != actor.PrincipalID || credential.ExpiresAt.Sub(credential.CreatedAt) != time.Hour {
			t.Fatal("issue returned incorrect credential metadata")
		}
		if read, authErr := reader.Authenticate(ctx, created.Secret); authErr != nil || read.ID != credential.ID || !read.ExpiresAt.Equal(credential.ExpiresAt) {
			t.Fatalf("independent authentication after prospective policy change: %+v %v", read, authErr)
		}
		assertCount(1, `SELECT count(*) FROM service_account_credentials WHERE id=$1 AND secret_hash=$2 AND to_jsonb(service_account_credentials)::text NOT LIKE '%'||$3||'%'`, credential.ID, service.HashAPIToken(created.Secret), created.Secret)
		assertCount(1, `SELECT count(*) FROM audit_events WHERE credential_id=$1 AND actor_principal_id=$2 AND request_id=$3 AND operation='service_account.credential.issue' AND to_jsonb(audit_events)::text NOT LIKE '%'||$4||'%'`, credential.ID, actor.PrincipalID, actor.RequestID, created.Secret)
		issued = append(issued, created)
	}
	if issued[0].Secret == issued[1].Secret || issued[0].Credential.ID == issued[1].Credential.ID {
		t.Fatal("rotation reissued an existing credential")
	}
	duplicate := issued[0].Credential
	duplicate.ID = uuid.NewString()
	duplicate.ServiceAccountID = unrelatedID
	_, duplicateErr := accounts.IssueCredential(ctx, duplicate, service.HashAPIToken(issued[0].Secret), actor)
	requirePrincipalSQLState(t, duplicateErr, "23505")
	for _, badScopes := range []string{"{}", "{admin}", "{build:read,artifact:read}", "{build:read,build:read}"} {
		_, scopesErr := db.ExecContext(ctx, `UPDATE service_account_credentials SET scopes=$2::text[] WHERE id=$1`, issued[0].Credential.ID, badScopes)
		requirePrincipalSQLState(t, scopesErr, "23514")
	}
	oldID, newID := issued[0].Credential.ID, issued[1].Credential.ID
	if revokeErr := accounts.RevokeCredential(ctx, unrelatedID, oldID, actor); !errors.Is(revokeErr, repository.ErrServiceAccountCredentialNotFound) {
		t.Fatalf("cross-owner revoke: %v", revokeErr)
	}
	if revokeErr := accounts.RevokeCredential(ctx, accountID, oldID, brokenAudit); revokeErr == nil {
		t.Fatal("revocation committed without audit")
	}
	assertCount(1, `SELECT count(*) FROM service_account_credentials WHERE id=$1 AND revoked_at IS NULL`, oldID)
	reader.RecordUse(ctx, issued[0].Credential)
	var firstUsed time.Time
	if readErr := db.QueryRowContext(ctx, `SELECT last_used_at FROM service_account_credentials WHERE id=$1`, oldID).Scan(&firstUsed); readErr != nil {
		t.Fatal(readErr)
	}
	for range 2 {
		reader.RecordUse(ctx, issued[0].Credential)
		assertCount(1, `SELECT count(*) FROM service_account_credentials WHERE id=$1 AND last_used_at=$2`, oldID, firstUsed)
		if revokeErr := accounts.RevokeCredential(ctx, accountID, oldID, actor); revokeErr != nil {
			t.Fatal(revokeErr)
		}
	}
	assertCount(1, `SELECT count(*) FROM audit_events WHERE credential_id=$1 AND operation='service_account.credential.revoke'`, oldID)
	if _, authErr := reader.Authenticate(ctx, issued[0].Secret); !errors.Is(authErr, service.ErrMachineCredentialInvalid) {
		t.Fatalf("revocation not visible in an independent repository: %v", authErr)
	}
	if _, disableErr := accounts.SetActive(ctx, accountID, false, brokenAudit, now); disableErr == nil {
		t.Fatal("account disabled without audit")
	}
	if _, authErr := reader.Authenticate(ctx, issued[1].Secret); authErr != nil {
		t.Fatalf("failed disable did not roll back: %v", authErr)
	}
	expired := duplicate
	expired.ID, expired.ServiceAccountID = uuid.NewString(), accountID
	expired.CreatedAt, expired.ExpiresAt = now.Add(-time.Hour), now.Add(-time.Minute)
	if _, insertErr := db.ExecContext(ctx, `INSERT INTO service_account_credentials (id,service_account_id,name,display_prefix,scopes,issued_by_principal_id,created_at,expires_at,secret_hash) VALUES ($1,$2,'expired','coyote_sa_AAAAAAAA','{artifact:read}',$3,$4,$5,$6)`, expired.ID, accountID, actor.PrincipalID, expired.CreatedAt, expired.ExpiresAt, strings.Repeat("a", 64)); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, resolveErr := independent.ResolveCredential(ctx, strings.Repeat("a", 64)); !errors.Is(resolveErr, repository.ErrServiceAccountCredentialNotFound) {
		t.Fatalf("expired credential resolved: %v", resolveErr)
	}
	for _, active := range []bool{false, true} {
		if _, transitionErr := accounts.SetActive(ctx, accountID, active, actor, time.Now().UTC()); transitionErr != nil {
			t.Fatal(transitionErr)
		}
		if _, authErr := reader.Authenticate(ctx, issued[1].Secret); !errors.Is(authErr, service.ErrMachineCredentialInvalid) {
			t.Fatalf("credential usable after active=%t: %v", active, authErr)
		}
	}
	assertCount(2, `SELECT count(*) FROM service_account_credentials WHERE id IN ($1,$2) AND revoked_at IS NOT NULL AND last_used_at IS NULL`, newID, expired.ID)
	assertCount(1, `SELECT count(*) FROM audit_events WHERE target_principal_id=$1 AND operation='service_account.disable' AND metadata='{"revoked_credential_count":2}'`, accountID)
	if listed, listErr := credentials.List(ctx, accountID); listErr != nil || len(listed) != 3 {
		t.Fatalf("list after permanent revocation: %+v %v", listed, listErr)
	}

	t.Run("expiry while blocked on owning principal", func(t *testing.T) {
		transaction, beginErr := db.BeginTx(ctx, nil)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		defer func() { _ = transaction.Rollback() }()
		var blocker int
		if lockErr := transaction.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM principals WHERE id=$1 FOR UPDATE`, accountID).Scan(&blocker); lockErr != nil {
			t.Fatal(lockErr)
		}
		var expires time.Time
		if readErr := transaction.QueryRowContext(ctx, `SELECT clock_timestamp()+interval '1 second'`).Scan(&expires); readErr != nil {
			t.Fatal(readErr)
		}
		result := make(chan error, 1)
		go func() {
			_, issueErr := credentials.Issue(ctx, accountID, "waiting expiration", scopes, &expires, actor)
			result <- issueErr
		}()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		var waiting bool
		for !waiting {
			select {
			case <-ticker.C:
				if waitErr := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, blocker).Scan(&waiting); waitErr != nil {
					t.Fatal(waitErr)
				}
			case early := <-result:
				t.Fatalf("issuance did not wait for owning principal: %v", early)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		if _, waitErr := transaction.ExecContext(ctx, `SELECT pg_sleep(GREATEST(0, EXTRACT(EPOCH FROM ($1::timestamptz-clock_timestamp()))))`, expires); waitErr != nil {
			t.Fatal(waitErr)
		}
		if unlockErr := transaction.Rollback(); unlockErr != nil && !errors.Is(unlockErr, sql.ErrTxDone) {
			t.Fatal(unlockErr)
		}
		if issueErr := <-result; !errors.Is(issueErr, repository.ErrServiceAccountCredentialExpiration) {
			t.Fatalf("credential that expired under lock was issued: %v", issueErr)
		}
		assertCount(0, `SELECT count(*) FROM service_account_credentials WHERE service_account_id=$1 AND name='waiting expiration'`, accountID)
	})

	t.Run("issue disable issue reactivate revoke serialize", func(t *testing.T) {
		transaction, beginErr := db.BeginTx(ctx, nil)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		defer func() { _ = transaction.Rollback() }()
		var blocker int
		if lockErr := transaction.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM principals WHERE id=$1 FOR UPDATE`, accountID).Scan(&blocker); lockErr != nil {
			t.Fatal(lockErr)
		}
		queued := issued[1].Credential
		queued.ID = uuid.NewString()
		queued.Name = "queued rotation"
		queued.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
		queued.ExpiresAt = queued.CreatedAt.Add(time.Hour)
		queuedHash := service.HashAPIToken(queued.ID)
		inactiveIssue := queued
		inactiveIssue.ID = uuid.NewString()
		operations := []struct {
			run  func(*ServiceAccountRepository) error
			want error
		}{
			{run: func(repo *ServiceAccountRepository) error {
				_, issueErr := repo.IssueCredential(ctx, queued, queuedHash, actor)
				return issueErr
			}},
			{run: func(repo *ServiceAccountRepository) error {
				_, disableErr := repo.SetActive(ctx, accountID, false, actor, time.Now().UTC())
				return disableErr
			}},
			{run: func(repo *ServiceAccountRepository) error {
				_, issueErr := repo.IssueCredential(ctx, inactiveIssue, service.HashAPIToken(inactiveIssue.ID), actor)
				return issueErr
			}, want: repository.ErrServiceAccountInactive},
			{run: func(repo *ServiceAccountRepository) error {
				_, activateErr := repo.SetActive(ctx, accountID, true, actor, time.Now().UTC())
				return activateErr
			}},
			{run: func(repo *ServiceAccountRepository) error {
				return repo.RevokeCredential(ctx, accountID, queued.ID, actor)
			}},
		}
		connectionConfig, parseErr := pgx.ParseConfig(strings.TrimSpace(os.Getenv("COYOTE_TEST_DATABASE_URL")))
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		results := make([]chan error, len(operations))
		prior := make([]string, 0, len(operations))
		for index, operation := range operations {
			name := fmt.Sprintf("pr3b-%s-%d", accountID, index)
			connection := connectionConfig.Copy()
			connection.RuntimeParams["application_name"] = name
			operationDB := stdlib.OpenDB(*connection)
			defer func() { _ = operationDB.Close() }()
			operationRepo := NewServiceAccountRepository(operationDB)
			result := make(chan error, 1)
			results[index] = result
			go func() { result <- operation.run(operationRepo) }()
			for ordered := false; !ordered; {
				select {
				case <-ticker.C:
					if readErr := db.QueryRowContext(ctx, `WITH RECURSIVE blockers(pid) AS (
						SELECT unnest(pg_blocking_pids(pid)) FROM pg_stat_activity WHERE application_name=$1
						UNION SELECT unnest(pg_blocking_pids(pid)) FROM blockers
					) SELECT EXISTS(SELECT FROM blockers WHERE pid=$2) AND
						(SELECT count(*) FROM blockers JOIN pg_stat_activity USING (pid) WHERE application_name=ANY($3::text[]))=cardinality($3::text[])`, name, blocker, prior).Scan(&ordered); readErr != nil {
						t.Fatal(readErr)
					}
				case early := <-result:
					t.Fatalf("operation %d did not wait: %v", index, early)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			prior = append(prior, name)
		}
		if unlockErr := transaction.Rollback(); unlockErr != nil {
			t.Fatal(unlockErr)
		}
		for index, operation := range operations {
			if runErr := <-results[index]; !errors.Is(runErr, operation.want) {
				t.Errorf("operation %d: %v, want %v", index, runErr, operation.want)
			}
		}
		assertCount(1, `SELECT count(*) FROM principals WHERE id=$1 AND status='active'`, accountID)
		assertCount(1, `SELECT count(*) FROM service_account_credentials WHERE id=$1 AND revoked_at IS NOT NULL`, queued.ID)
		assertCount(0, `SELECT count(*) FROM service_account_credentials WHERE id=$1`, inactiveIssue.ID)
		assertCount(0, `SELECT count(*) FROM audit_events WHERE credential_id=$1 AND operation='service_account.credential.revoke'`, queued.ID)
		if _, resolveErr := independent.ResolveCredential(ctx, queuedHash); !errors.Is(resolveErr, repository.ErrServiceAccountCredentialNotFound) {
			t.Fatalf("concurrent disable/reactivate revived credential: %v", resolveErr)
		}
	})
}
