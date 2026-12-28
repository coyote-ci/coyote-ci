-- +goose Up
CREATE TABLE installation_lifecycle (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    completed_at TIMESTAMPTZ,
    accepted_epoch BIGINT NOT NULL CHECK (accepted_epoch > 0),
    accepted_intent TEXT NOT NULL CHECK (accepted_intent IN ('normal', 'recovery')),
    CHECK (accepted_intent <> 'recovery' OR completed_at IS NOT NULL)
);

-- +goose StatementBegin
DO $$
DECLARE
    target_check TEXT;
    metadata_check TEXT;
BEGIN
    SELECT pg_get_expr(conbin, conrelid) INTO STRICT target_check FROM pg_constraint
        WHERE conrelid = 'audit_events'::regclass AND conname = 'audit_target_check';
    SELECT pg_get_expr(conbin, conrelid) INTO STRICT metadata_check FROM pg_constraint
        WHERE conrelid = 'audit_events'::regclass AND conname = 'audit_iam_metadata_check';

    EXECUTE format($check$
        ALTER TABLE audit_events
            DROP CONSTRAINT audit_target_check,
            DROP CONSTRAINT audit_iam_metadata_check,
            ADD CONSTRAINT audit_target_check CHECK ((CASE WHEN target_kind = 'installation'
                THEN target_id = '00000000-0000-0000-0000-000000000001'::uuid
                    AND project_id IS NULL AND target_principal_id IS NULL AND credential_id IS NULL
                ELSE (%s) END) IS TRUE) NOT VALID,
            ADD CONSTRAINT audit_iam_metadata_check CHECK ((CASE
                WHEN target_kind = 'installation' OR split_part(operation, '.', 1) = 'installation' THEN
                    target_kind = 'installation' AND audience = 'system' AND outcome = 'success' AND actor_origin = 'system'
                    AND jsonb_typeof(metadata->'epoch') = 'number' AND metadata->'epoch' >= '1'::jsonb
                    AND metadata->'epoch' <= '9223372036854775807'::jsonb
                    AND CASE WHEN operation = 'installation.accept_recovery' THEN
                        metadata->>'intent' = 'recovery' AND metadata->>'previous_intent' IN ('normal', 'recovery')
                        AND jsonb_typeof(metadata->'previous_epoch') = 'number'
                        AND metadata->'previous_epoch' >= '1'::jsonb AND metadata->'previous_epoch' < metadata->'epoch'
                        AND metadata - ARRAY['epoch', 'intent', 'previous_epoch', 'previous_intent'] = '{}'
                    ELSE operation IN ('installation.commission', 'installation.adopt') AND metadata->>'intent' = 'normal'
                        AND metadata - ARRAY['epoch', 'intent'] = '{}'
                    END
                ELSE (%s) END) IS TRUE) NOT VALID
    $check$, target_check, metadata_check);
    EXECUTE format('COMMENT ON CONSTRAINT audit_target_check ON audit_events IS %L', target_check);
    EXECUTE format('COMMENT ON CONSTRAINT audit_iam_metadata_check ON audit_events IS %L', metadata_check);
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
DECLARE
    target_check TEXT;
    metadata_check TEXT;
BEGIN
    LOCK TABLE installation_lifecycle, audit_events IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM installation_lifecycle) OR EXISTS (SELECT FROM audit_events WHERE target_kind = 'installation') THEN
        RAISE EXCEPTION 'installation lifecycle has recorded state; use a forward fix';
    END IF;
    SELECT obj_description(oid, 'pg_constraint') INTO STRICT target_check FROM pg_constraint
        WHERE conrelid = 'audit_events'::regclass AND conname = 'audit_target_check';
    SELECT obj_description(oid, 'pg_constraint') INTO STRICT metadata_check FROM pg_constraint
        WHERE conrelid = 'audit_events'::regclass AND conname = 'audit_iam_metadata_check';
    EXECUTE format($check$
        ALTER TABLE audit_events
            DROP CONSTRAINT audit_target_check,
            DROP CONSTRAINT audit_iam_metadata_check,
            ADD CONSTRAINT audit_target_check CHECK (%s) NOT VALID,
            ADD CONSTRAINT audit_iam_metadata_check CHECK (%s) NOT VALID
    $check$, target_check, metadata_check);
END;
$$;
-- +goose StatementEnd
DROP TABLE installation_lifecycle;