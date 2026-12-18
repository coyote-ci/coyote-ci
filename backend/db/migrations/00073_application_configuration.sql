-- +goose Up
CREATE TABLE application_config_groups (
    id UUID PRIMARY KEY,
    group_key TEXT NOT NULL UNIQUE CHECK (group_key ~ '^[a-z][a-z0-9_]{0,62}$'),
    active_revision BIGINT
);

CREATE TABLE application_config_revisions (
    group_id UUID NOT NULL REFERENCES application_config_groups(id),
    revision BIGINT NOT NULL CHECK (revision > 0),
    owner TEXT NOT NULL CHECK (owner IN ('deployment', 'application')),
    activation_epoch BIGINT CHECK (activation_epoch > 0),
    settings JSONB NOT NULL CHECK (jsonb_typeof(settings) = 'object'),
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (group_id, revision),
    CHECK ((owner = 'application') = (activation_epoch IS NOT NULL))
);

ALTER TABLE application_config_groups ADD CONSTRAINT application_config_active_revision_fk
    FOREIGN KEY (id, active_revision) REFERENCES application_config_revisions(group_id, revision);

CREATE TABLE application_config_credentials (
    group_id UUID NOT NULL REFERENCES application_config_groups(id),
    slot TEXT NOT NULL CHECK (slot ~ '^[a-z][a-z0-9_]{0,62}$'),
    logical_version BIGINT NOT NULL CHECK (logical_version > 0),
    storage_generation UUID NOT NULL UNIQUE,
    format_version SMALLINT NOT NULL CHECK (format_version = 1),
    key_id TEXT NOT NULL CHECK (key_id ~ '^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$'),
    nonce BYTEA NOT NULL CHECK (octet_length(nonce) = 12),
    ciphertext BYTEA NOT NULL CHECK (octet_length(ciphertext) BETWEEN 17 AND 65552),
    PRIMARY KEY (group_id, slot),
    FOREIGN KEY (group_id, logical_version) REFERENCES application_config_revisions(group_id, revision)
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
            ADD CONSTRAINT audit_target_check CHECK (CASE WHEN target_kind = 'application_configuration'
                THEN project_id IS NULL AND target_principal_id IS NULL AND credential_id IS NULL
                ELSE (%s) END) NOT VALID,
            ADD CONSTRAINT audit_iam_metadata_check CHECK ((CASE WHEN target_kind = 'application_configuration'
                THEN metadata - 'revision' = '{}' AND jsonb_typeof(metadata->'revision') = 'number'
                     AND metadata->>'revision' ~ '^[1-9][0-9]{0,18}$'
                ELSE (%s) END) IS TRUE) NOT VALID
        $check$, target_check, metadata_check);
END;
$$;
-- +goose StatementEnd

ALTER TABLE audit_events ADD CONSTRAINT audit_application_configuration_operation_check CHECK (
    CASE WHEN target_kind = 'application_configuration' THEN
        audience = 'system' AND outcome = 'success' AND actor_origin <> 'legacy'
        AND operation IN ('application_configuration.activate', 'application_configuration.update',
            'application_configuration.restore', 'application_configuration.credential_replace',
            'application_configuration.credential_clear', 'application_configuration.credential_reencrypt')
    ELSE split_part(operation, '.', 1) <> 'application_configuration' END
) NOT VALID;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'migration 73 cannot be reversed automatically; use a forward fix';
END;
$$;
-- +goose StatementEnd