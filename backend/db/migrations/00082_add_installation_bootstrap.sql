-- +goose Up
CREATE TABLE installation_bootstrap (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    epoch BIGINT CHECK (epoch > 0),
    code_digest BYTEA CHECK (octet_length(code_digest) = 32),
    code_expires_at TIMESTAMPTZ,
    session_digest BYTEA CHECK (octet_length(session_digest) = 32),
    session_expires_at TIMESTAMPTZ,
    CHECK ((code_digest IS NULL) = (code_expires_at IS NULL)),
    CHECK ((session_digest IS NULL) = (session_expires_at IS NULL)),
    CHECK (num_nonnulls(code_digest, session_digest) = CASE WHEN epoch IS NULL THEN 0 ELSE 1 END)
);
INSERT INTO installation_bootstrap DEFAULT VALUES;

-- +goose StatementBegin
DO $$
DECLARE
    previous_check TEXT;
    previous_comment TEXT;
BEGIN
    SELECT pg_get_expr(conbin, conrelid), obj_description(oid, 'pg_constraint')
        INTO STRICT previous_check, previous_comment FROM pg_constraint
        WHERE conrelid = 'audit_events'::regclass AND conname = 'audit_iam_metadata_check';
    EXECUTE format($check$
        ALTER TABLE audit_events DROP CONSTRAINT audit_iam_metadata_check,
            ADD CONSTRAINT audit_iam_metadata_check CHECK ((CASE WHEN operation IN (
                'installation.setup_code_issue', 'installation.setup_code_replace', 'installation.setup_code_redeem'
            ) THEN target_kind = 'installation' AND audience = 'system' AND outcome = 'success' AND actor_origin = 'system'
                AND jsonb_typeof(metadata->'epoch') = 'number' AND metadata->'epoch' >= '1'::jsonb
                AND metadata->'epoch' <= '9223372036854775807'::jsonb AND metadata->>'intent' = 'normal'
                AND metadata - ARRAY['epoch', 'intent'] = '{}'
            ELSE (%s) END) IS TRUE) NOT VALID
    $check$, previous_check);
    EXECUTE format('COMMENT ON CONSTRAINT audit_iam_metadata_check ON audit_events IS %L',
        json_build_array(previous_check, previous_comment)::text);
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
DECLARE
    previous_check JSON;
BEGIN
    LOCK TABLE installation_bootstrap, audit_events IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM audit_events WHERE operation IN (
        'installation.setup_code_issue', 'installation.setup_code_replace', 'installation.setup_code_redeem'
    )) THEN
        RAISE EXCEPTION 'installation bootstrap has been used; use a forward fix';
    END IF;
    SELECT obj_description(oid, 'pg_constraint')::json INTO STRICT previous_check
        FROM pg_constraint WHERE conrelid = 'audit_events'::regclass AND conname = 'audit_iam_metadata_check';
    EXECUTE 'ALTER TABLE audit_events DROP CONSTRAINT audit_iam_metadata_check';
    EXECUTE format('ALTER TABLE audit_events ADD CONSTRAINT audit_iam_metadata_check CHECK (%s) NOT VALID', previous_check->>0);
    EXECUTE format('COMMENT ON CONSTRAINT audit_iam_metadata_check ON audit_events IS %L', previous_check->>1);
END;
$$;
-- +goose StatementEnd
DROP TABLE installation_bootstrap;