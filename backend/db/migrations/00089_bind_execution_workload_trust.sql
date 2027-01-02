-- +goose Up
ALTER TABLE execution_attempt_evidence ADD COLUMN kubernetes_trust jsonb NOT NULL DEFAULT '{}'::jsonb;

-- +goose Down
ALTER TABLE execution_attempt_evidence DROP COLUMN kubernetes_trust;