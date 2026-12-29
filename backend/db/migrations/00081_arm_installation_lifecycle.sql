-- +goose Up
ALTER TABLE installation_lifecycle ADD COLUMN armed_epoch BIGINT
    CHECK (armed_epoch > 0 AND armed_epoch <= accepted_epoch);

-- +goose StatementBegin
CREATE FUNCTION preserve_installation_arming() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.armed_epoch IS NOT NULL THEN
        IF TG_OP = 'DELETE' OR NEW.armed_epoch IS DISTINCT FROM OLD.armed_epoch THEN
            RAISE EXCEPTION 'installation arming is permanent; use a forward fix';
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER preserve_installation_arming BEFORE UPDATE OR DELETE ON installation_lifecycle
    FOR EACH ROW EXECUTE FUNCTION preserve_installation_arming();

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
            ADD CONSTRAINT audit_iam_metadata_check CHECK ((CASE WHEN operation = 'installation.arm' THEN
                target_kind = 'installation' AND audience = 'system' AND outcome = 'success' AND actor_origin = 'system'
                AND jsonb_typeof(metadata->'epoch') = 'number' AND metadata->'epoch' >= '1'::jsonb
                AND metadata->'epoch' <= '9223372036854775807'::jsonb
                AND metadata->>'intent' IN ('normal', 'recovery')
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
    LOCK TABLE installation_lifecycle, audit_events IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM installation_lifecycle WHERE armed_epoch IS NOT NULL)
        OR EXISTS (SELECT FROM audit_events WHERE operation = 'installation.arm') THEN
        RAISE EXCEPTION 'installation lifecycle is armed; use a forward fix';
    END IF;
    SELECT obj_description(oid, 'pg_constraint')::json INTO STRICT previous_check FROM pg_constraint
        WHERE conrelid = 'audit_events'::regclass AND conname = 'audit_iam_metadata_check';
    EXECUTE format('ALTER TABLE audit_events DROP CONSTRAINT audit_iam_metadata_check,
        ADD CONSTRAINT audit_iam_metadata_check CHECK (%s) NOT VALID', previous_check->>0);
    EXECUTE format('COMMENT ON CONSTRAINT audit_iam_metadata_check ON audit_events IS %L', previous_check->>1);
END;
$$;
-- +goose StatementEnd
DROP TRIGGER preserve_installation_arming ON installation_lifecycle;
DROP FUNCTION preserve_installation_arming();
ALTER TABLE installation_lifecycle DROP COLUMN armed_epoch;