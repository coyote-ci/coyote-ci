-- +goose Up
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
            ADD CONSTRAINT audit_iam_metadata_check CHECK ((CASE WHEN operation = 'installation.complete'
                THEN target_kind = 'installation' AND audience = 'system' AND outcome = 'success' AND actor_origin = 'system'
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
    LOCK TABLE audit_events IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM audit_events WHERE operation = 'installation.complete') THEN
        RAISE EXCEPTION 'installation completion has been used; use a forward fix';
    END IF;
    SELECT obj_description(oid, 'pg_constraint')::json INTO STRICT previous_check
        FROM pg_constraint WHERE conrelid = 'audit_events'::regclass AND conname = 'audit_iam_metadata_check';
    EXECUTE 'ALTER TABLE audit_events DROP CONSTRAINT audit_iam_metadata_check';
    EXECUTE format('ALTER TABLE audit_events ADD CONSTRAINT audit_iam_metadata_check CHECK (%s) NOT VALID', previous_check->>0);
    EXECUTE format('COMMENT ON CONSTRAINT audit_iam_metadata_check ON audit_events IS %L', previous_check->>1);
END;
$$;
-- +goose StatementEnd