package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

func (repo *InstallationBootstrapRepository) WizardProgress(ctx context.Context, policy domain.InstallationLifecyclePolicy, session [32]byte,
	update func(*domain.InstallationWizardProgress, time.Time, time.Time) error) (domain.InstallationWizardProgress, error) {
	var progress domain.InstallationWizardProgress
	expires, _, err := repo.withSession(ctx, policy, session, update != nil, func(tx *sql.Tx, now, expiresAt time.Time) error {
		var data []byte
		readErr := tx.QueryRowContext(ctx, `SELECT progress FROM installation_wizard WHERE epoch=$1`, policy.Epoch).Scan(&data)
		if readErr == nil {
			if decodeErr := json.Unmarshal(data, &progress); decodeErr != nil {
				return decodeErr
			}
		} else if !errors.Is(readErr, sql.ErrNoRows) {
			return readErr
		}
		if progress.Verification != nil && progress.Verification.Session != session {
			progress.Verification = nil
		}
		if progress.Verification != nil && progress.Verification.Proof != nil && !now.Before(progress.Verification.Proof.ExpiresAt) {
			progress.Verification = nil
		}
		if update == nil {
			return nil
		}
		if updateErr := update(&progress, now, expiresAt); updateErr != nil {
			return updateErr
		}
		data, encodeErr := json.Marshal(progress)
		if encodeErr != nil {
			return encodeErr
		}
		_, writeErr := tx.ExecContext(ctx, `INSERT INTO installation_wizard (epoch, progress) VALUES ($1,$2)
			ON CONFLICT (epoch) DO UPDATE SET progress=EXCLUDED.progress`, policy.Epoch, string(data))
		return writeErr
	})
	if err != nil {
		return domain.InstallationWizardProgress{}, err
	}
	if expires.IsZero() {
		return domain.InstallationWizardProgress{}, domain.ErrInstallationWizardSession
	}
	return progress, nil
}
