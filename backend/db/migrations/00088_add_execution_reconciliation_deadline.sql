-- +goose Up
ALTER TABLE execution_attempt_evidence
    ADD COLUMN reconciliation_phase TEXT CHECK (reconciliation_phase IN ('prelaunch', 'command', 'post_command')),
    ADD COLUMN reconciliation_deadline TIMESTAMPTZ,
    ADD COLUMN reconciliation_interruption_deadline TIMESTAMPTZ,
    ADD CONSTRAINT execution_reconciliation_deadline_requires_phase
        CHECK (reconciliation_phase IS NOT NULL OR
            (reconciliation_deadline IS NULL AND reconciliation_interruption_deadline IS NULL));

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    LOCK TABLE execution_attempt_evidence IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM execution_attempt_evidence WHERE reconciliation_phase IS NOT NULL) THEN
        RAISE EXCEPTION 'execution reconciliation has been used; use a forward fix';
    END IF;
    ALTER TABLE execution_attempt_evidence DROP CONSTRAINT execution_reconciliation_deadline_requires_phase,
        DROP COLUMN reconciliation_interruption_deadline, DROP COLUMN reconciliation_deadline, DROP COLUMN reconciliation_phase;
END;
$$;
-- +goose StatementEnd