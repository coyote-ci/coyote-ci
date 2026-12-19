-- +goose Up
DROP TABLE auth_provider_recovery;
ALTER TABLE principals DROP CONSTRAINT principals_recovery_state_key;
ALTER TABLE users DROP CONSTRAINT users_recovery_binding_key;
ALTER TABLE oidc_registrations DROP CONSTRAINT oidc_registrations_recovery_issuer_key;

ALTER TABLE principals ADD CONSTRAINT principals_local_recovery_state_key UNIQUE (id, kind, status, global_role);
ALTER TABLE users
    ADD COLUMN oidc_unbound BOOLEAN GENERATED ALWAYS AS (oidc_issuer IS NULL AND oidc_subject IS NULL) STORED,
    ADD CONSTRAINT users_local_recovery_unbound_key UNIQUE (id, oidc_unbound);

CREATE TABLE local_auth_recovery (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    user_id UUID NOT NULL,
    kind TEXT GENERATED ALWAYS AS ('human'::text) STORED,
    status TEXT GENERATED ALWAYS AS ('active'::text) STORED,
    global_role TEXT GENERATED ALWAYS AS ('admin'::text) STORED,
    oidc_unbound BOOLEAN GENERATED ALWAYS AS (TRUE) STORED,
    credential_generation BIGINT NOT NULL CHECK (credential_generation > 0),
    descriptor_fingerprint BYTEA NOT NULL CHECK (octet_length(descriptor_fingerprint) = 32),
    throttle_window TIMESTAMPTZ NOT NULL DEFAULT '-infinity',
    throttle_attempts SMALLINT NOT NULL DEFAULT 0 CHECK (throttle_attempts BETWEEN 0 AND 6),
    CONSTRAINT local_auth_recovery_principal_fkey FOREIGN KEY (user_id, kind, status, global_role)
        REFERENCES principals (id, kind, status, global_role),
    CONSTRAINT local_auth_recovery_profile_fkey FOREIGN KEY (user_id, oidc_unbound)
        REFERENCES users (id, oidc_unbound)
);

-- Schema 75 proofs did not carry local actor or target intent. Cascading removes their browser attempts.
DELETE FROM auth_provider_verifications;
UPDATE oidc_login_requests SET expires_at = LEAST(expires_at, statement_timestamp());
UPDATE users SET auth_generation = auth_generation + 1;

ALTER TABLE audit_events
    DROP CONSTRAINT audit_actor_check,
    DROP CONSTRAINT audit_iam_metadata_check,
    ADD CONSTRAINT audit_actor_check CHECK ((CASE actor_origin
        WHEN 'legacy' THEN actor_kind IS NULL AND actor_principal_id IS NOT NULL AND actor_credential_id IS NULL
        WHEN 'oidc' THEN actor_kind = 'human' AND actor_principal_id IS NOT NULL AND actor_credential_id IS NULL
        WHEN 'local_recovery' THEN actor_kind = 'human' AND actor_principal_id IS NOT NULL AND actor_credential_id IS NULL
        WHEN 'trusted_header' THEN actor_kind = 'human' AND actor_principal_id IS NOT NULL AND actor_credential_id IS NULL
        WHEN 'human_pat' THEN actor_kind = 'human' AND actor_principal_id IS NOT NULL AND actor_credential_id IS NOT NULL
        WHEN 'machine_credential' THEN actor_kind = 'service_account' AND actor_principal_id IS NOT NULL AND actor_credential_id IS NOT NULL
        WHEN 'bootstrap' THEN actor_kind IS NULL AND actor_principal_id IS NULL AND actor_credential_id IS NULL
        WHEN 'auth_disabled' THEN actor_kind IS NULL AND actor_principal_id IS NULL AND actor_credential_id IS NULL
        WHEN 'system' THEN actor_kind IS NULL AND actor_principal_id IS NULL AND actor_credential_id IS NULL
        ELSE FALSE END) IS TRUE) NOT VALID,
    ADD CONSTRAINT audit_local_auth_recovery_check CHECK ((CASE
        WHEN operation IN ('local_auth_recovery.initialize', 'local_auth_recovery.apply_generation') THEN
            actor_origin = 'system' AND target_kind = 'principal' AND project_id IS NULL AND audience = 'system'
            AND outcome = 'success' AND metadata = '{}'
        WHEN operation = 'local_auth_recovery.login' THEN
            actor_origin = 'local_recovery' AND target_kind = 'principal' AND target_id = actor_principal_id
            AND project_id IS NULL AND audience = 'system' AND outcome = 'success' AND metadata = '{}'
        WHEN actor_origin = 'local_recovery' AND target_kind = 'application_configuration' THEN
            project_id IS NULL AND audience = 'system' AND outcome = 'success'
            AND operation IN ('application_configuration.activate', 'application_configuration.update',
                'application_configuration.credential_replace', 'application_configuration.credential_clear')
        WHEN actor_origin = 'local_recovery' THEN
            target_kind = 'principal' AND project_id IS NULL AND audience = 'system'
            AND operation IN ('human_user.provision', 'human_user.profile_update', 'human_user.promote', 'human_user.demote',
                'human_user.disable', 'human_user.reactivate', 'human_user.oidc_approve', 'human_user.oidc_revoke')
        ELSE TRUE END) IS TRUE) NOT VALID,
    ADD CONSTRAINT audit_iam_metadata_check CHECK ((CASE
        WHEN target_kind = 'application_configuration' THEN
            metadata - 'revision' = '{}' AND jsonb_typeof(metadata->'revision') = 'number'
            AND metadata->>'revision' ~ '^[1-9][0-9]{0,18}$'
        WHEN operation = 'oidc_registration.pin' OR target_kind = 'oidc_registration' THEN
            target_kind = 'oidc_registration' AND operation = 'oidc_registration.pin' AND outcome = 'success'
            AND audience = 'system' AND actor_origin = 'system'
            AND metadata->>'registration_id' ~ '^[a-z0-9][a-z0-9_-]{0,62}$'
            AND metadata = jsonb_build_object('registration_id', metadata->>'registration_id')
        WHEN operation IN ('human_user.oidc_approve', 'human_user.oidc_revoke') THEN
            target_kind = 'principal' AND outcome = 'success' AND audience = 'system'
            AND (actor_origin IN ('oidc', 'local_recovery') OR (actor_origin = 'bootstrap' AND operation = 'human_user.oidc_approve'))
            AND (actor_origin <> 'local_recovery' OR metadata->>'method' = 'exact_subject')
            AND metadata->>'registration_id' ~ '^[a-z0-9][a-z0-9_-]{0,62}$'
            AND metadata->>'method' IN ('verified_email', 'exact_subject')
            AND metadata = jsonb_build_object('registration_id', metadata->>'registration_id', 'method', metadata->>'method')
        WHEN actor_origin = 'legacy' OR operation LIKE 'service_account.%' OR operation LIKE 'directory_mapping.%' THEN TRUE
        WHEN outcome = 'denied' THEN CASE operation
            WHEN 'human_user.disable' THEN metadata = '{"reason":"last_active_administrator"}'
            WHEN 'human_user.demote' THEN metadata = '{"reason":"last_active_administrator"}'
            WHEN 'human_user.oidc_bind' THEN actor_origin = 'system' AND metadata = '{"reason":"oidc_binding_conflict"}'
            ELSE FALSE END
        WHEN outcome <> 'success' THEN FALSE
        WHEN operation = 'project.update' THEN metadata <> '{}'
            AND metadata <@ '{"name_changed":true,"slug_changed":true,"description_changed":true,"visibility_changed":true}'::jsonb
        WHEN operation = 'project_membership.grant' THEN
            metadata - 'after_role' = '{}' AND metadata->>'after_role' IN ('owner','maintainer','viewer')
        WHEN operation = 'project_membership.change_role' THEN
            metadata - ARRAY['before_role','after_role'] = '{}'
            AND metadata->>'before_role' IN ('owner','maintainer','viewer')
            AND metadata->>'after_role' IN ('owner','maintainer','viewer')
            AND metadata->>'before_role' <> metadata->>'after_role'
        WHEN operation = 'project_membership.remove' THEN
            metadata - 'before_role' = '{}' AND metadata->>'before_role' IN ('owner','maintainer','viewer')
        WHEN operation = 'human_user.disable' THEN
            metadata - 'revoked_credential_count' = '{}' AND jsonb_typeof(metadata->'revoked_credential_count') = 'number'
            AND metadata->>'revoked_credential_count' ~ '^[0-9]{1,19}$'
        WHEN operation = 'human_pat.issue' THEN
            metadata - ARRAY['scopes','expires_at'] = '{}' AND jsonb_typeof(metadata->'scopes') = 'array'
            AND metadata->'scopes' <> '[]' AND metadata->'scopes' <@ '["project:read","build:read","build:logs",
                "artifact:read","build:run","version:assign","channel:promote","build:cancel"]'
            AND (NOT metadata ? 'expires_at' OR (jsonb_typeof(metadata->'expires_at') = 'string'
                AND metadata->>'expires_at' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$'))
        ELSE metadata = '{}' END) IS TRUE) NOT VALID;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    RAISE EXCEPTION 'migration 76 cannot be reversed automatically; use a forward fix';
END $$;
-- +goose StatementEnd