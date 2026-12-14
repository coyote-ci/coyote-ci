package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/repository"
)

type NotificationInstanceSettingsRepository struct {
	db *sql.DB
}

func NewNotificationInstanceSettingsRepository(db *sql.DB) *NotificationInstanceSettingsRepository {
	return &NotificationInstanceSettingsRepository{db: db}
}

const notificationInstanceSettingsColumns = `default_commit_author_failure_email_enabled, default_commit_author_success_email_enabled, created_at, updated_at`

const notificationDefaultsAuditID = "247324e8-6e6c-42d2-a73c-84036d223dc2"

func (r *NotificationInstanceSettingsRepository) PatchAudited(ctx context.Context, failure, success *bool, now time.Time) (domain.NotificationInstanceSettings, error) {
	return auditTransaction(ctx, r.db, func(tx *sql.Tx) (domain.NotificationInstanceSettings, error) {
		if _, seedErr := tx.ExecContext(ctx, `INSERT INTO notification_instance_settings
			(singleton, default_commit_author_failure_email_enabled, default_commit_author_success_email_enabled, created_at, updated_at)
			VALUES (TRUE, TRUE, FALSE, $1, $1) ON CONFLICT (singleton) DO NOTHING`, now); seedErr != nil {
			return domain.NotificationInstanceSettings{}, seedErr
		}
		current, err := scanNotificationInstanceSettings(tx.QueryRowContext(ctx, `SELECT `+notificationInstanceSettingsColumns+`
			FROM notification_instance_settings WHERE singleton = TRUE FOR UPDATE`))
		if err != nil {
			return domain.NotificationInstanceSettings{}, err
		}
		if (failure == nil || *failure == current.DefaultCommitAuthorFailureEmailEnabled) &&
			(success == nil || *success == current.DefaultCommitAuthorSuccessEmailEnabled) {
			return current, nil
		}
		updated, updateErr := scanNotificationInstanceSettings(tx.QueryRowContext(ctx, `UPDATE notification_instance_settings SET
			default_commit_author_failure_email_enabled=COALESCE($1, default_commit_author_failure_email_enabled),
			default_commit_author_success_email_enabled=COALESCE($2, default_commit_author_success_email_enabled), updated_at=$3
			WHERE singleton = TRUE RETURNING `+notificationInstanceSettingsColumns, failure, success, now))
		if updateErr != nil {
			return domain.NotificationInstanceSettings{}, updateErr
		}
		return updated, appendResourceAudit(ctx, tx, domain.AuditTargetNotificationDefaults, notificationDefaultsAuditID, "",
			domain.AuditNotificationDefaultsUpdate, now, domain.AuditAudienceSystem)
	})
}

func (r *NotificationInstanceSettingsRepository) Get(ctx context.Context) (domain.NotificationInstanceSettings, error) {
	const query = `
		SELECT ` + notificationInstanceSettingsColumns + `
		FROM notification_instance_settings
		WHERE singleton = TRUE
	`

	settings, err := scanNotificationInstanceSettings(r.db.QueryRowContext(ctx, query))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotificationInstanceSettings{}, repository.ErrNotificationInstanceSettingsNotFound
		}
		return domain.NotificationInstanceSettings{}, err
	}
	return settings, nil
}

func (r *NotificationInstanceSettingsRepository) Upsert(ctx context.Context, settings domain.NotificationInstanceSettings) (domain.NotificationInstanceSettings, error) {
	const query = `
		INSERT INTO notification_instance_settings (
			singleton,
			default_commit_author_failure_email_enabled,
			default_commit_author_success_email_enabled,
			created_at,
			updated_at
		)
		VALUES (TRUE, $1, $2, $3, $4)
		ON CONFLICT (singleton)
		DO UPDATE SET
			default_commit_author_failure_email_enabled = EXCLUDED.default_commit_author_failure_email_enabled,
			default_commit_author_success_email_enabled = EXCLUDED.default_commit_author_success_email_enabled,
			updated_at = EXCLUDED.updated_at
		RETURNING ` + notificationInstanceSettingsColumns + `
	`

	return scanNotificationInstanceSettings(r.db.QueryRowContext(ctx, query,
		settings.DefaultCommitAuthorFailureEmailEnabled,
		settings.DefaultCommitAuthorSuccessEmailEnabled,
		settings.CreatedAt,
		settings.UpdatedAt,
	))
}

func scanNotificationInstanceSettings(scanner rowScanner) (domain.NotificationInstanceSettings, error) {
	var settings domain.NotificationInstanceSettings
	err := scanner.Scan(
		&settings.DefaultCommitAuthorFailureEmailEnabled,
		&settings.DefaultCommitAuthorSuccessEmailEnabled,
		&settings.CreatedAt,
		&settings.UpdatedAt,
	)
	if err != nil {
		return domain.NotificationInstanceSettings{}, err
	}
	return settings, nil
}
