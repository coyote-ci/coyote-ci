-- +goose Up
CREATE TABLE directory_registrations (
    registration_id TEXT PRIMARY KEY CHECK (btrim(registration_id) <> ''),
    provider TEXT NOT NULL CHECK (btrim(provider) <> ''),
    tenant_id TEXT NOT NULL CHECK (btrim(tenant_id) <> ''),
    UNIQUE (registration_id, provider, tenant_id)
);

CREATE TABLE directory_mappings (
    id UUID PRIMARY KEY,
    registration_id TEXT NOT NULL,
    provider TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    group_id TEXT NOT NULL CHECK (btrim(group_id) <> '' AND position('@' IN group_id) = 0),
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('viewer', 'maintainer')),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    FOREIGN KEY (registration_id, provider, tenant_id)
        REFERENCES directory_registrations (registration_id, provider, tenant_id),
    UNIQUE (registration_id, group_id, project_id)
);
CREATE INDEX directory_mappings_project_idx ON directory_mappings (project_id);

CREATE TABLE directory_membership_evidence (
    mapping_id UUID NOT NULL REFERENCES directory_mappings(id) ON DELETE CASCADE,
    principal_id UUID NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
    attempt_id UUID,
    lease_until TIMESTAMPTZ,
    next_attempt_at TIMESTAMPTZ NOT NULL,
    mapping_revision BIGINT,
    auth_generation BIGINT,
    observed_at TIMESTAMPTZ,
    expires_at TIMESTAMPTZ,
    PRIMARY KEY (mapping_id, principal_id),
    CHECK ((attempt_id IS NULL) = (lease_until IS NULL)),
    CHECK ((mapping_revision IS NULL AND auth_generation IS NULL AND observed_at IS NULL AND expires_at IS NULL)
        OR (mapping_revision IS NOT NULL AND auth_generation IS NOT NULL AND observed_at IS NOT NULL AND expires_at IS NOT NULL
            AND mapping_revision > 0 AND auth_generation > 0 AND expires_at > observed_at))
);
CREATE INDEX directory_evidence_principal_idx ON directory_membership_evidence (principal_id);
CREATE INDEX directory_evidence_expiry_idx ON directory_membership_evidence (expires_at) WHERE expires_at IS NOT NULL;

ALTER TABLE audit_events
    DROP CONSTRAINT audit_target_check,
    DROP CONSTRAINT audit_iam_metadata_check,
    ADD CONSTRAINT audit_target_check CHECK ((CASE
        WHEN target_kind = 'principal' THEN target_id = target_principal_id AND credential_id IS NULL
        WHEN target_kind = 'credential' THEN target_id = credential_id AND target_principal_id IS NOT NULL
        WHEN target_kind = 'project_membership' THEN target_id = target_principal_id AND project_id IS NOT NULL AND credential_id IS NULL
        WHEN target_kind = 'project' THEN target_id = project_id AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN target_kind IN ('source_credential', 'scm_app_registration', 'scm_connection', 'scm_repository',
            'notification_target', 'notification_defaults', 'slack_workspace_integration') THEN
            project_id IS NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN target_kind IN ('notification_subscription', 'build', 'execution_job', 'artifact', 'managed_image_version',
            'application_release', 'job', 'directory_mapping') THEN
            project_id IS NOT NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN target_kind = 'directory_evidence' THEN
            project_id IS NOT NULL AND target_principal_id IS NOT NULL AND credential_id IS NULL
        ELSE FALSE END) IS TRUE) NOT VALID,
    ADD CONSTRAINT audit_iam_metadata_check CHECK ((CASE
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
        ELSE metadata = '{}' END) IS TRUE) NOT VALID,
    ADD CONSTRAINT audit_directory_operation_check CHECK ((CASE
        WHEN target_kind = 'directory_mapping' OR operation LIKE 'directory_mapping.%' THEN
            target_kind = 'directory_mapping' AND outcome = 'success' AND audience = 'system'
            AND CASE operation
                WHEN 'directory_mapping.create' THEN metadata->>'after_role' IN ('viewer', 'maintainer')
                    AND metadata = jsonb_build_object('after_role', metadata->>'after_role')
                WHEN 'directory_mapping.update' THEN metadata->>'before_role' IN ('viewer', 'maintainer')
                    AND metadata->>'after_role' IN ('viewer', 'maintainer')
                    AND metadata->>'before_role' <> metadata->>'after_role'
                    AND metadata = jsonb_build_object('before_role', metadata->>'before_role', 'after_role', metadata->>'after_role')
                WHEN 'directory_mapping.delete' THEN metadata->>'before_role' IN ('viewer', 'maintainer')
                    AND metadata = jsonb_build_object('before_role', metadata->>'before_role')
                ELSE FALSE END
        WHEN target_kind = 'directory_evidence' OR operation LIKE 'directory_evidence.%' THEN
            target_kind = 'directory_evidence' AND outcome = 'success' AND audience = 'system' AND actor_origin = 'system'
            AND operation IN ('directory_evidence.confirm', 'directory_evidence.remove', 'directory_evidence.expire') AND metadata = '{}'
        ELSE TRUE END) IS TRUE) NOT VALID;

-- Existing audit rows already passed the narrower migration 69 checks. NOT VALID
-- preserves validation of new writes without scanning the ledger under an exclusive lock.

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'migration 70 cannot be reversed automatically; use a forward fix';
END;
$$;
-- +goose StatementEnd