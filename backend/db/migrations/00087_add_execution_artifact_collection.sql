-- +goose Up
CREATE TABLE execution_artifact_plans (
    execution_job_id UUID PRIMARY KEY REFERENCES execution_attempt_evidence(execution_job_id) ON DELETE CASCADE,
    digest TEXT NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
    scope_count INTEGER NOT NULL CHECK (scope_count >= 0)
);

CREATE TABLE execution_artifact_scopes (
    execution_job_id UUID NOT NULL REFERENCES execution_artifact_plans(execution_job_id) ON DELETE CASCADE,
    position INTEGER NOT NULL CHECK (position >= 0),
    scope_key TEXT NOT NULL CHECK (scope_key = 'build' OR scope_key ~ '^[0-9a-f-]{36}$'),
    definition JSONB NOT NULL CHECK (jsonb_typeof(definition) = 'object'),
    claim_digest TEXT CHECK (claim_digest ~ '^[0-9a-f]{64}$'),
    failed BOOLEAN NOT NULL DEFAULT FALSE,
    sealed_count BIGINT CHECK (sealed_count >= 0),
    sealed_digest TEXT CHECK (sealed_digest ~ '^[0-9a-f]{64}$'),
    PRIMARY KEY (execution_job_id, position),
    UNIQUE (execution_job_id, scope_key),
    CHECK (num_nonnulls(sealed_count, sealed_digest) IN (0, 2)),
    CHECK (claim_digest IS NOT NULL OR (NOT failed AND sealed_count IS NULL)),
    CHECK (NOT failed OR sealed_count IS NULL)
);

CREATE TABLE execution_artifact_uploads (
    execution_job_id UUID NOT NULL,
    scope_key TEXT NOT NULL,
    ordinal BIGINT NOT NULL CHECK (ordinal >= 0),
    logical_path TEXT NOT NULL CHECK (logical_path <> ''),
    checksum TEXT NOT NULL CHECK (checksum ~ '^[0-9a-f]{64}$'),
    size_bytes BIGINT NOT NULL CHECK (size_bytes >= 0),
    claim_digest TEXT NOT NULL CHECK (claim_digest ~ '^[0-9a-f]{64}$'),
    artifact_id UUID,
    PRIMARY KEY (execution_job_id, scope_key, ordinal),
    UNIQUE (execution_job_id, scope_key, logical_path),
    FOREIGN KEY (execution_job_id, scope_key) REFERENCES execution_artifact_scopes(execution_job_id, scope_key) ON DELETE CASCADE
);

COMMENT ON COLUMN execution_artifact_uploads.artifact_id IS 'Historical publication identifier; independent of artifact retention. NULL means pending.';

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    LOCK TABLE execution_artifact_plans IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM execution_artifact_plans) THEN
        RAISE EXCEPTION 'execution artifact collection has been used; use a forward fix';
    END IF;
    DROP TABLE execution_artifact_uploads, execution_artifact_scopes, execution_artifact_plans;
END;
$$;
-- +goose StatementEnd