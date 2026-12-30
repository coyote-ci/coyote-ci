-- +goose Up
CREATE TABLE execution_attempt_evidence (
    execution_job_id UUID PRIMARY KEY REFERENCES build_jobs(id) ON DELETE CASCADE,
    protocol_version SMALLINT NOT NULL CHECK (protocol_version > 0),
    backend TEXT NOT NULL CHECK (backend IN ('kubernetes', 'docker')),
    operation_policy JSONB NOT NULL CHECK (jsonb_typeof(operation_policy) = 'object' AND octet_length(operation_policy::text) <= 1024),
    runtime_instance_id TEXT CHECK (octet_length(runtime_instance_id) BETWEEN 1 AND 256),
    launch_request_id UUID,
    launch_authorized_at TIMESTAMPTZ,
    facts JSONB NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(facts) = 'object' AND octet_length(facts::text) <= 8192),
    CHECK (num_nonnulls(runtime_instance_id, launch_request_id, launch_authorized_at) IN (0, 3))
);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    LOCK TABLE execution_attempt_evidence IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM execution_attempt_evidence) THEN
        RAISE EXCEPTION 'execution evidence has been used; use a forward fix';
    END IF;
    DROP TABLE execution_attempt_evidence;
END;
$$;
-- +goose StatementEnd