package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

func TestInstallationDirectoryClaimOrderingPostgres(t *testing.T) {
	for _, ordering := range []string{"transition_first", "claim_first"} {
		t.Run(ordering, func(t *testing.T) {
			db, replica, fixtureCtx, _ := installationTestDB(t)
			ctx, cancel := context.WithTimeout(fixtureCtx, 10*time.Second)
			defer cancel()
			const issuer = "https://accounts.google.com"
			const project = "00000000-0000-0000-0000-000000000001"
			scope := domain.DirectoryScope{RegistrationID: "directory", Provider: "google_workspace", TenantID: "Cexpected"}
			user := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
			mappingID, oldToken := uuid.NewString(), uuid.NewString()
			installationExec(t, db, ctx, `INSERT INTO installation_lifecycle (accepted_epoch, accepted_intent, completed_at) VALUES (7,'normal',now())`)
			installationExec(t, db, ctx, `UPDATE users SET oidc_issuer=$2,oidc_subject='directory-user' WHERE id=$1`, user.ID, issuer)
			installationExec(t, db, ctx, `INSERT INTO directory_registrations VALUES ($1,$2,$3)`, scope.RegistrationID, scope.Provider, scope.TenantID)
			installationExec(t, db, ctx, `INSERT INTO directory_mappings (id,registration_id,provider,tenant_id,group_id,project_id,role)
				VALUES ($1,$2,$3,$4,'groupid',$5,'viewer')`, mappingID, scope.RegistrationID, scope.Provider, scope.TenantID, project)
			installationExec(t, db, ctx, `INSERT INTO directory_membership_evidence (mapping_id,principal_id,attempt_id,lease_until,next_attempt_at)
				VALUES ($1,$2,$3,now()-interval '1 minute',now()-interval '2 minutes')`, mappingID, user.ID, oldToken)
			var claimPID int
			if readErr := replica.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&claimPID); readErr != nil {
				t.Fatal(readErr)
			}
			type claimResult struct {
				attempts []domain.DirectoryAttempt
				err      error
			}
			startClaim := func() <-chan claimResult {
				result := make(chan claimResult, 1)
				go func() {
					normal := managedInstallationAuthContext(ctx, 7, domain.InstallationIntentNormal)
					attempts, claimErr := NewDirectoryRepository(replica).ClaimDirectoryAttempts(normal, scope, []string{issuer}, 1, time.Minute)
					result <- claimResult{attempts, claimErr}
				}()
				return result
			}
			commitRecovery := func(tx *sql.Tx) {
				t.Helper()
				if _, writeErr := tx.ExecContext(ctx, `UPDATE installation_lifecycle SET accepted_epoch=8, accepted_intent='recovery'`); writeErr != nil {
					t.Fatal(writeErr)
				}
				if commitErr := tx.Commit(); commitErr != nil {
					t.Fatal(commitErr)
				}
			}
			if ordering == "transition_first" {
				evidence := func() string {
					t.Helper()
					var row string
					if readErr := db.QueryRowContext(ctx, `SELECT to_jsonb(e)::text FROM directory_membership_evidence e WHERE mapping_id=$1 AND principal_id=$2`,
						mappingID, user.ID).Scan(&row); readErr != nil {
						t.Fatal(readErr)
					}
					return row
				}
				before := evidence()
				transition, transitionPID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
				if lockErr := lockAuthProviderCatalog(ctx, transition, false); lockErr != nil {
					t.Fatal(lockErr)
				}
				claimed := startClaim()
				waitForHumanAuthBlock(t, ctx, db, claimPID, transitionPID)
				commitRecovery(transition)
				if result := <-claimed; !errors.Is(result.err, ErrInstallationConflict) || len(result.attempts) != 0 {
					t.Fatalf("stale claim was not rejected: %+v", result)
				}
				if after := evidence(); after != before {
					t.Fatalf("stale claim changed evidence: before %s, after %s", before, after)
				}
				return
			}

			rowLock, rowPID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
			if _, lockErr := rowLock.ExecContext(ctx, `SELECT 1 FROM directory_membership_evidence WHERE mapping_id=$1 AND principal_id=$2 FOR UPDATE`, mappingID, user.ID); lockErr != nil {
				t.Fatal(lockErr)
			}
			claimed := startClaim()
			waitForHumanAuthBlock(t, ctx, db, claimPID, rowPID)
			transition, transitionPID := beginInstallationTestTransaction(t, ctx, db, sql.LevelReadCommitted)
			locked := make(chan error, 1)
			go func() { locked <- lockAuthProviderCatalog(ctx, transition, false) }()
			waitForHumanAuthBlock(t, ctx, db, transitionPID, claimPID)
			if commitErr := rowLock.Commit(); commitErr != nil {
				t.Fatal(commitErr)
			}
			if lockErr := <-locked; lockErr != nil {
				t.Fatal(lockErr)
			}
			result := <-claimed
			if result.err != nil || len(result.attempts) != 1 || result.attempts[0].PrincipalID != user.ID {
				t.Fatalf("authorized claim failed: %+v", result)
			}
			var token string
			var leaseUntil time.Time
			if readErr := transition.QueryRowContext(ctx, `SELECT attempt_id,lease_until FROM directory_membership_evidence WHERE mapping_id=$1 AND principal_id=$2`,
				mappingID, user.ID).Scan(&token, &leaseUntil); readErr != nil {
				t.Fatal(readErr)
			}
			if token == oldToken || token != result.attempts[0].Token || !leaseUntil.Equal(result.attempts[0].StartedAt.Add(time.Minute)) {
				t.Fatalf("transition did not see committed claim: token %s, lease until %s", token, leaseUntil)
			}
			commitRecovery(transition)
		})
	}
}

func TestDirectoryReconciliationPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	repo := NewDirectoryRepository(db)
	replica := NewDirectoryRepository(db)
	users := NewUserRepository(db)
	scope := domain.DirectoryScope{RegistrationID: uuid.NewString(), Provider: "google_workspace", TenantID: "Cexpected"}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM oidc_registrations WHERE id=$1`, scope.RegistrationID) })
	user := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	issuer, subject := "https://accounts.google.com", uuid.NewString()
	const project = "00000000-0000-0000-0000-000000000001"
	now := time.Now().UTC()
	actor := domain.HumanAuditActor(user.ID, domain.AuditOriginOIDC, uuid.NewString())
	authority := domain.OIDCAuthority{RegistrationID: scope.RegistrationID, Tenant: scope.TenantID}
	if pinErr := users.PinOIDCRegistration(ctx, domain.OIDCRegistrationPin{OIDCAuthority: authority, Issuer: issuer,
		HostedDomain: "example.test", DirectoryTenant: scope.TenantID}); pinErr != nil {
		t.Fatal(pinErr)
	}
	approval := domain.OIDCApproval{OIDCAuthority: authority, Method: domain.OIDCExactSubject, Issuer: issuer, Subject: subject}
	if approveErr := users.SetOIDCApproval(ctx, user.ID, &approval, actor, now); approveErr != nil {
		t.Fatal(approveErr)
	}
	admission := domain.OIDCAdmission{OIDCAuthority: authority, TenantVerified: true}
	if _, bindErr := users.ResolveOIDC(ctx, issuer, subject, user.Email, nil, now, admission); bindErr != nil {
		t.Fatal(bindErr)
	}
	if pinErr := repo.PinScope(ctx, scope); pinErr != nil {
		t.Fatal(pinErr)
	}
	wrongScope := scope
	wrongScope.TenantID = "Cother"
	if pinErr := replica.PinScope(ctx, wrongScope); !errors.Is(pinErr, ErrDirectoryScopeConflict) {
		t.Fatalf("expected tenant conflict: %v", pinErr)
	}
	input := domain.DirectoryMapping{DirectoryScope: scope, GroupID: "groupid", ProjectID: project, Role: domain.ProjectMemberRoleMaintainer}
	if _, createErr := repo.CreateMapping(ctx, input, domain.AuditActor{}, now); !errors.Is(createErr, domain.ErrInvalidAuditEvent) {
		t.Fatalf("expected transactional mapping rollback: %v", createErr)
	}
	mapping, err := repo.CreateMapping(ctx, input, actor, now)
	if err != nil {
		t.Fatal(err)
	}
	execSQL := func(query string, args ...any) {
		t.Helper()
		if _, execErr := db.ExecContext(ctx, query, args...); execErr != nil {
			t.Fatal(execErr)
		}
	}
	execSQL(`INSERT INTO project_memberships VALUES ($1,$2,'viewer',now(),now())`, project, user.ID)
	cleanupAdministratorTestUser(t, db, user.ID)
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE target_id=$1 OR target_principal_id=$2`, mapping.ID, user.ID)
		_, _ = db.Exec(`DELETE FROM directory_mappings WHERE id=$1`, mapping.ID)
		_, _ = db.Exec(`DELETE FROM directory_registrations WHERE registration_id=$1`, scope.RegistrationID)
		_, _ = db.Exec(`DELETE FROM project_memberships WHERE principal_id=$1`, user.ID)
	})
	claim := func(store *DirectoryRepository) ([]domain.DirectoryAttempt, error) {
		return store.ClaimDirectoryAttempts(ctx, scope, []string{issuer}, 1, time.Minute)
	}
	one := func(store *DirectoryRepository) domain.DirectoryAttempt {
		t.Helper()
		attempts, claimErr := claim(store)
		if claimErr != nil || len(attempts) != 1 || attempts[0].PrincipalID != user.ID {
			t.Fatalf("expected one bound human attempt, got %d: %v", len(attempts), claimErr)
		}
		return attempts[0]
	}
	finish := func(attempt domain.DirectoryAttempt, verdict domain.DirectoryVerdict) bool {
		t.Helper()
		stale, finishErr := repo.FinishDirectoryAttempt(ctx, attempt, verdict, 5*time.Minute, 15*time.Minute, 30*time.Minute)
		if finishErr != nil {
			t.Fatal(finishErr)
		}
		return stale
	}
	window := func() (sql.NullTime, sql.NullTime) {
		t.Helper()
		var observed, expires sql.NullTime
		if readErr := db.QueryRowContext(ctx, `SELECT observed_at,expires_at FROM directory_membership_evidence WHERE mapping_id=$1 AND principal_id=$2`,
			mapping.ID, user.ID).Scan(&observed, &expires); readErr != nil {
			t.Fatal(readErr)
		}
		return observed, expires
	}
	countAudit := func(operation domain.AuditOperation, want int) {
		t.Helper()
		var count int
		if readErr := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE target_id=$1 AND operation=$2`, mapping.ID, operation).
			Scan(&count); readErr != nil || count != want {
			t.Fatalf("%s count=%d, want %d: %v", operation, count, want, readErr)
		}
	}
	due := func() {
		execSQL(`UPDATE directory_membership_evidence SET next_attempt_at=now()-interval '1 second' WHERE mapping_id=$1`, mapping.ID)
	}
	forceLeaseExpiry := func() {
		execSQL(`UPDATE directory_membership_evidence SET lease_until=now()-interval '1 second' WHERE mapping_id=$1`, mapping.ID)
	}
	checkRole := func(lookupScope domain.DirectoryScope, generation int64, want domain.ProjectMemberRole) {
		t.Helper()
		roles, lookupErr := replica.EffectiveDirectoryRoles(ctx, lookupScope, []string{issuer}, user.ID, generation, []string{project, uuid.NewString()})
		if lookupErr != nil || roles[project] != want || len(roles) > 1 {
			t.Fatalf("effective roles = %v, want %q: %v", roles, want, lookupErr)
		}
		if want != "" {
			execSQL(`UPDATE users SET oidc_issuer='urn:coyote:identity:github.com', oidc_subject='123' WHERE id=$1`, user.ID)
			unrelated, unrelatedErr := replica.EffectiveDirectoryRoles(ctx, lookupScope, []string{issuer}, user.ID, generation, []string{project})
			execSQL(`UPDATE users SET oidc_issuer=$2, oidc_subject=$3 WHERE id=$1`, user.ID, issuer, subject)
			if unrelatedErr != nil || len(unrelated) != 0 {
				t.Fatalf("GitHub identity received Google directory roles: %v, %v", unrelated, unrelatedErr)
			}
		}
	}

	t.Run("skip locked principal before inserting evidence", func(t *testing.T) {
		tx, beginErr := db.BeginTx(ctx, nil)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		defer func() { _ = tx.Rollback() }()
		if _, lockErr := lockHumanPrincipal(ctx, tx, user.ID); lockErr != nil {
			t.Fatal(lockErr)
		}
		claimCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		attempts, claimErr := replica.ClaimDirectoryAttempts(claimCtx, scope, []string{issuer}, 1, time.Minute)
		if claimErr != nil || len(attempts) != 0 {
			t.Fatalf("claim should skip the locked principal: got %d attempts, err=%v", len(attempts), claimErr)
		}
	})

	var wg sync.WaitGroup
	results := make(chan []domain.DirectoryAttempt, 2)
	errs := make(chan error, 2)
	start := make(chan struct{})
	for _, store := range []*DirectoryRepository{repo, replica} {
		wg.Go(func() {
			<-start
			attempts, claimErr := claim(store)
			results <- attempts
			errs <- claimErr
		})
	}
	close(start)
	wg.Wait()
	for range 2 {
		if claimErr := <-errs; claimErr != nil {
			t.Fatal(claimErr)
		}
	}
	attempts := append(<-results, (<-results)...)
	if len(attempts) != 1 {
		t.Fatalf("replicas claimed the same pair %d times", len(attempts))
	}
	forceLeaseExpiry()
	current := one(replica)
	finish(current, domain.DirectoryPresent)
	checkRole(scope, current.AuthGeneration, domain.ProjectMemberRoleMaintainer)
	status, statusErr := repo.GetDirectoryStatus(ctx, scope, []string{issuer}, mapping.ID, user.ID, 15*time.Minute)
	if statusErr != nil || status.State != "fresh" || status.InProgress || status.ObservedAt == nil || status.ExpiresAt == nil || status.NextAttemptAt == nil {
		t.Fatalf("unexpected reconciliation status: %+v, %v", status, statusErr)
	}
	if _, statusErr = repo.GetDirectoryStatus(ctx, wrongScope, []string{issuer}, mapping.ID, user.ID, time.Minute); !errors.Is(statusErr, repository.ErrDirectoryMappingNotFound) {
		t.Fatalf("status read crossed the tenant boundary: %v", statusErr)
	}
	second, secondErr := repo.CreateMapping(ctx, domain.DirectoryMapping{DirectoryScope: scope, ProjectID: project, GroupID: "secondgroup", Role: domain.ProjectMemberRoleViewer}, actor, now)
	if secondErr != nil {
		t.Fatal(secondErr)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE target_id=$1`, second.ID)
		_, _ = db.Exec(`DELETE FROM directory_mappings WHERE id=$1`, second.ID)
	})
	execSQL(`INSERT INTO directory_membership_evidence (mapping_id,principal_id,next_attempt_at,mapping_revision,auth_generation,observed_at,expires_at)
		SELECT $1,principal_id,next_attempt_at,1,auth_generation,observed_at,expires_at FROM directory_membership_evidence WHERE mapping_id=$2`, second.ID, mapping.ID)
	checkRole(scope, current.AuthGeneration, domain.ProjectMemberRoleMaintainer)
	if provenance, lookupErr := repo.DirectoryRoleProvenance(ctx, scope, []string{issuer}, project, user.ID); lookupErr != nil || provenance != domain.ProjectMemberRoleMaintainer {
		t.Fatalf("directory provenance = %q: %v", provenance, lookupErr)
	}
	listed, listErr := repo.ListDirectoryMappings(ctx, scope, uuid.Nil.String(), 1)
	if listErr != nil || len(listed) != 1 {
		t.Fatalf("mapping list failed to enforce its bound: %v, %v", listed, listErr)
	}
	last, listErr := repo.ListDirectoryMappings(ctx, scope, listed[0].ID, 1)
	if listErr != nil || len(last) != 1 || last[0].ID == listed[0].ID {
		t.Fatalf("mapping list cursor did not advance: %v, %v", last, listErr)
	}
	if deleteErr := repo.DeleteMapping(ctx, scope, second.ID, second.Revision, actor, now); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if _, changeErr := repo.ChangeMappingRole(ctx, scope, mapping.ID, mapping.Revision, domain.ProjectMemberRoleViewer, domain.AuditActor{}, now); !errors.Is(changeErr, domain.ErrInvalidAuditEvent) {
		t.Fatalf("expected role and evidence rollback on audit failure: %v", changeErr)
	}
	checkRole(scope, current.AuthGeneration, domain.ProjectMemberRoleMaintainer)
	checkRole(wrongScope, current.AuthGeneration, "")
	checkRole(scope, current.AuthGeneration+1, "")
	otherRegistration := scope
	otherRegistration.RegistrationID = uuid.NewString()
	checkRole(otherRegistration, current.AuthGeneration, "")
	execSQL(`UPDATE directory_membership_evidence SET mapping_revision=2 WHERE mapping_id=$1`, mapping.ID)
	checkRole(scope, current.AuthGeneration, "")
	execSQL(`UPDATE directory_membership_evidence SET mapping_revision=1 WHERE mapping_id=$1`, mapping.ID)
	finish(attempts[0], domain.DirectoryAbsent)
	_, expiry := window()
	if !expiry.Valid || !expiry.Time.Equal(current.StartedAt.Add(30*time.Minute)) {
		t.Fatal("stale removal changed the replacement observation")
	}
	countAudit(domain.AuditDirectoryEvidenceConfirm, 1)
	due()
	finish(one(repo), domain.DirectoryPresent)
	countAudit(domain.AuditDirectoryEvidenceConfirm, 1)
	execSQL(`UPDATE directory_membership_evidence SET observed_at=now()-interval '16 minutes' WHERE mapping_id=$1`, mapping.ID)
	observed, expiry := window()
	due()
	if !finish(one(repo), domain.DirectoryUnknown) {
		t.Fatal("unknown result should report stale last-good evidence")
	}
	if afterObserved, afterExpiry := window(); afterObserved != observed || afterExpiry != expiry {
		t.Fatal("unknown changed last-good evidence or expiry")
	}
	due()
	finish(one(repo), domain.DirectoryAbsent)
	if _, afterExpiry := window(); afterExpiry.Valid {
		t.Fatal("authoritative absence did not retract evidence")
	}
	countAudit(domain.AuditDirectoryEvidenceRemove, 1)
	due()
	finish(one(repo), domain.DirectoryPresent)
	execSQL(`UPDATE directory_membership_evidence SET observed_at=now()-interval '31 minutes',expires_at=now()-interval '1 minute' WHERE mapping_id=$1`, mapping.ID)
	checkRole(scope, current.AuthGeneration, "")
	status, statusErr = repo.GetDirectoryStatus(ctx, scope, []string{issuer}, mapping.ID, user.ID, 15*time.Minute)
	if statusErr != nil || status.State != "expired" {
		t.Fatalf("status before expiry cleanup = %s, %v", status.State, statusErr)
	}
	for _, store := range []*DirectoryRepository{repo, replica} {
		if expireErr := store.ExpireDirectoryEvidence(ctx, scope, 10); expireErr != nil {
			t.Fatal(expireErr)
		}
	}
	countAudit(domain.AuditDirectoryEvidenceExpire, 1)
	due()
	beforeDisable := one(repo)
	finish(beforeDisable, domain.DirectoryPresent)
	checkRole(scope, beforeDisable.AuthGeneration, domain.ProjectMemberRoleMaintainer)
	due()
	beforeDisable = one(repo)
	for _, status := range []domain.PrincipalStatus{domain.PrincipalStatusInactive, domain.PrincipalStatusActive} {
		if _, statusErr := users.SetHumanStatus(ctx, user.ID, status, actor, now); statusErr != nil {
			t.Fatal(statusErr)
		}
		checkRole(scope, beforeDisable.AuthGeneration, "")
	}
	finish(beforeDisable, domain.DirectoryPresent)
	checkRole(scope, beforeDisable.AuthGeneration+1, "")
	due()
	beforeRevision := one(repo)
	revised, changeErr := repo.ChangeMappingRole(ctx, scope, mapping.ID, mapping.Revision, domain.ProjectMemberRoleViewer, actor, now)
	if changeErr != nil || revised.Revision != mapping.Revision+1 {
		t.Fatalf("mapping revision: %v, %v", revised.Revision, changeErr)
	}
	finish(beforeRevision, domain.DirectoryPresent)
	countAudit(domain.AuditDirectoryMappingUpdate, 1)
	beforeDelete := one(repo)
	if deleteErr := repo.DeleteMapping(ctx, scope, mapping.ID, revised.Revision, domain.AuditActor{}, now); !errors.Is(deleteErr, domain.ErrInvalidAuditEvent) {
		t.Fatalf("expected mapping deletion rollback: %v", deleteErr)
	}
	constraint := "reject_directory_" + uuid.NewString()[:8]
	execSQL(`ALTER TABLE audit_events ADD CONSTRAINT ` + constraint + ` CHECK (operation <> 'directory_evidence.confirm' OR target_id <> '` + mapping.ID + `'::uuid) NOT VALID`)
	t.Cleanup(func() { _, _ = db.Exec(`ALTER TABLE audit_events DROP CONSTRAINT IF EXISTS ` + constraint) })
	if _, finishErr := repo.FinishDirectoryAttempt(ctx, beforeDelete, domain.DirectoryPresent, time.Minute, 15*time.Minute, 30*time.Minute); finishErr == nil {
		t.Fatal("expected evidence audit write to fail")
	}
	if _, afterExpiry := window(); afterExpiry.Valid {
		t.Fatal("audit failure did not roll back evidence")
	}
	execSQL(`ALTER TABLE audit_events DROP CONSTRAINT ` + constraint)
	finish(beforeDelete, domain.DirectoryPresent)
	due()
	beforeDelete = one(repo)
	if deleteErr := repo.DeleteMapping(ctx, scope, mapping.ID, revised.Revision, actor, now); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	finish(beforeDelete, domain.DirectoryPresent)
	countAudit(domain.AuditDirectoryMappingDelete, 1)
	checkRole(scope, beforeDisable.AuthGeneration+1, "")
	countAudit(domain.AuditDirectoryEvidenceRemove, 3)
	audit := NewAuditEventRepository(db)
	query := repository.AuditQuery{Limit: 10, Filters: repository.AuditFilters{TargetID: mapping.ID, Operation: domain.AuditDirectoryMappingUpdate}}
	systemRows, systemErr := audit.ListSystem(ctx, query)
	if systemErr != nil || len(systemRows) != 1 {
		t.Fatalf("missing system mapping update: %v, %v", systemRows, systemErr)
	}
	var metadata domain.DirectoryMappingAuditMetadata
	if decodeErr := json.Unmarshal(systemRows[0].Metadata, &metadata); decodeErr != nil || metadata.Before != domain.ProjectMemberRoleMaintainer || metadata.After != domain.ProjectMemberRoleViewer {
		t.Fatalf("mapping update role attribution = %+v, %v", metadata, decodeErr)
	}
	if _, writeErr := db.ExecContext(ctx, `UPDATE audit_events SET metadata=metadata||'{"group_id":"private-group"}' WHERE id=$1`, systemRows[0].ID); writeErr == nil {
		t.Fatal("directory audit metadata accepted a group ID")
	}
	projectRows, projectionErr := audit.ListProject(ctx, project, query)
	if projectionErr != nil || len(projectRows) != 0 {
		t.Fatalf("project audit leaked system mapping policy: %v, %v", projectRows, projectionErr)
	}
	var manualRole string
	if readErr := db.QueryRowContext(ctx, `SELECT role FROM project_memberships WHERE project_id=$1 AND principal_id=$2`, project, user.ID).
		Scan(&manualRole); readErr != nil || manualRole != "viewer" {
		t.Fatalf("reconciliation changed the manual grant: %s, %v", manualRole, readErr)
	}
}

func TestDirectoryProjectDeletionPostgres(t *testing.T) {
	db, ctx := principalTestDB(t)
	projects, repo := NewProjectRepository(db), NewDirectoryRepository(db)
	owner := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	cleanupAdministratorTestUser(t, db, owner.ID)
	member := createAdministratorTestUser(t, ctx, db, domain.GlobalRoleUser)
	cleanupAdministratorTestUser(t, db, member.ID)
	actor := domain.HumanAuditActor(owner.ID, domain.AuditOriginOIDC, uuid.NewString())
	now := time.Now().UTC()
	projectID := uuid.NewString()
	project := domain.Project{ID: projectID, Name: "Directory project", Slug: "directory-" + projectID, CreatedAt: now, UpdatedAt: now}
	scope := domain.DirectoryScope{RegistrationID: uuid.NewString(), Provider: "google_workspace", TenantID: "Cexpected"}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM audit_events WHERE project_id=$1`, projectID)
		_, _ = db.Exec(`DELETE FROM projects WHERE id=$1`, projectID)
		_, _ = db.Exec(`DELETE FROM directory_registrations WHERE registration_id=$1`, scope.RegistrationID)
	})
	if _, createErr := projects.CreateAudited(ctx, project, actor); createErr != nil {
		t.Fatal(createErr)
	}
	if pinErr := repo.PinScope(ctx, scope); pinErr != nil {
		t.Fatal(pinErr)
	}
	mapping, err := repo.CreateMapping(ctx, domain.DirectoryMapping{DirectoryScope: scope, GroupID: "groupid", ProjectID: projectID,
		Role: domain.ProjectMemberRoleMaintainer}, actor, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, seedErr := db.ExecContext(ctx, `INSERT INTO directory_membership_evidence
		(mapping_id,principal_id,next_attempt_at,mapping_revision,auth_generation,observed_at,expires_at)
		VALUES($1,$2,$3,1,1,$3,$4)`, mapping.ID, member.ID, now, now.Add(30*time.Minute)); seedErr != nil {
		t.Fatal(seedErr)
	}
	issuer := "https://directory-" + projectID + ".example"
	users := NewUserRepository(db)
	admission := approveOIDCFixture(t, ctx, users, member.ID, issuer)
	if _, bindErr := users.ResolveOIDC(ctx, issuer, uuid.NewString(), member.Email, nil, now, admission); bindErr != nil {
		t.Fatal(bindErr)
	}
	attempts, claimErr := repo.ClaimDirectoryAttempts(ctx, scope, []string{issuer}, 1, time.Minute)
	if claimErr != nil || len(attempts) != 1 {
		t.Fatalf("expected one directory attempt, got %d: %v", len(attempts), claimErr)
	}

	operationCtx, cancel := context.WithCancel(ctx)
	var operations sync.WaitGroup
	defer func() {
		cancel()
		operations.Wait()
	}()
	gate, gateErr := db.BeginTx(operationCtx, nil)
	if gateErr != nil {
		t.Fatal(gateErr)
	}
	defer func() { _ = gate.Rollback() }()
	var gatePID int
	if lockErr := gate.QueryRowContext(operationCtx, `SELECT pg_backend_pid() FROM projects WHERE id=$1 FOR UPDATE`, projectID).Scan(&gatePID); lockErr != nil {
		t.Fatal(lockErr)
	}
	start := func(run func() error) <-chan error {
		result := make(chan error, 1)
		operations.Go(func() { result <- run() })
		return result
	}
	waitBlocked := func(name string, blockerPID int, queryPattern string, result <-chan error) int {
		t.Helper()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case early := <-result:
				t.Fatalf("%s completed before blocking: %v", name, early)
			case <-operationCtx.Done():
				t.Fatalf("waiting for %s to block: %v", name, operationCtx.Err())
			case <-ticker.C:
				var waiterPID int
				if readErr := db.QueryRowContext(operationCtx, `WITH RECURSIVE waiters(pid) AS (
					SELECT $1::int
					UNION SELECT a.pid FROM pg_stat_activity a JOIN waiters w ON w.pid=ANY(pg_blocking_pids(a.pid))
				) SELECT COALESCE(min(a.pid),0) FROM pg_stat_activity a JOIN waiters USING(pid)
				WHERE a.pid<>$1 AND a.query LIKE $2`, blockerPID, queryPattern).Scan(&waiterPID); readErr != nil {
					t.Fatalf("inspect %s wait: %v", name, readErr)
				}
				if waiterPID != 0 {
					return waiterPID
				}
			}
		}
	}
	deleted := start(func() error { return projects.DeleteAudited(operationCtx, projectID, actor, now) })
	waitBlocked("project deletion", gatePID, "%FROM projects%FOR UPDATE%", deleted)
	upserted := start(func() error {
		_, upsertErr := NewProjectMembershipRepository(db).Upsert(operationCtx, domain.ProjectMembership{
			ProjectID: projectID, PrincipalID: member.ID, Role: domain.ProjectMemberRoleViewer, CreatedAt: now, UpdatedAt: now,
		}, actor)
		return upsertErr
	})
	membershipPID := waitBlocked("membership creation", gatePID, "%INSERT INTO project_memberships%", upserted)
	finished := start(func() error {
		_, finishErr := repo.FinishDirectoryAttempt(operationCtx, attempts[0], domain.DirectoryPresent, 5*time.Minute, 15*time.Minute, 30*time.Minute)
		return finishErr
	})
	waitBlocked("directory finish", membershipPID, "%", finished)
	if unlockErr := gate.Rollback(); unlockErr != nil {
		t.Fatal(unlockErr)
	}
	if deleteErr := <-deleted; deleteErr != nil {
		t.Fatal(deleteErr)
	}
	if upsertErr := <-upserted; !errors.Is(upsertErr, repository.ErrProjectNotFound) {
		t.Errorf("membership creation should see the deleted project: %v", upsertErr)
	}
	if finishErr := <-finished; finishErr != nil {
		t.Errorf("directory finish should skip the deleted mapping: %v", finishErr)
	}
	var deletes, retractions, mappings int
	if queryErr := db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE operation='directory_mapping.delete'),
		count(*) FILTER (WHERE operation='directory_evidence.remove'),
		(SELECT count(*) FROM directory_mappings WHERE id=$1) FROM audit_events WHERE target_id=$1 AND project_id=$2`, mapping.ID, projectID).
		Scan(&deletes, &retractions, &mappings); queryErr != nil || deletes != 1 || retractions != 1 || mappings != 0 {
		t.Fatalf("deletes=%d retractions=%d mappings=%d: %v", deletes, retractions, mappings, queryErr)
	}
}
