-- +goose Up
CREATE TABLE oidc_registrations (
    id TEXT PRIMARY KEY CHECK (id ~ '^[a-z0-9][a-z0-9_-]{0,62}$'),
    audit_id UUID NOT NULL UNIQUE,
    issuer TEXT NOT NULL CHECK (btrim(issuer) <> ''),
    tenant TEXT NOT NULL CHECK (btrim(tenant) = tenant AND tenant <> ''),
    hosted_domain TEXT NOT NULL,
    directory_tenant TEXT NOT NULL,
    UNIQUE (id, tenant)
);

CREATE TABLE oidc_first_binding_approvals (
    user_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    registration_id TEXT NOT NULL,
    tenant TEXT NOT NULL,
    method TEXT NOT NULL CHECK (method IN ('verified_email', 'exact_subject')),
    issuer TEXT,
    subject TEXT,
    revoked BOOLEAN NOT NULL DEFAULT FALSE,
    FOREIGN KEY (registration_id, tenant) REFERENCES oidc_registrations (id, tenant),
    CHECK ((method = 'verified_email' AND issuer IS NULL AND subject IS NULL)
        OR (method = 'exact_subject' AND issuer IS NOT NULL AND subject IS NOT NULL
            AND btrim(issuer) <> '' AND btrim(subject) <> ''))
);

CREATE UNIQUE INDEX oidc_first_binding_approval_subject_key
    ON oidc_first_binding_approvals (registration_id, tenant, issuer, subject)
    WHERE method = 'exact_subject' AND NOT revoked;

ALTER TABLE audit_events
    DROP CONSTRAINT audit_target_check,
    DROP CONSTRAINT audit_iam_metadata_check,
    ADD CONSTRAINT audit_target_check CHECK ((CASE
        WHEN target_kind = 'principal' THEN target_id = target_principal_id AND credential_id IS NULL
        WHEN target_kind = 'credential' THEN target_id = credential_id AND target_principal_id IS NOT NULL
        WHEN target_kind = 'project_membership' THEN target_id = target_principal_id AND project_id IS NOT NULL AND credential_id IS NULL
        WHEN target_kind = 'project' THEN target_id = project_id AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN target_kind IN ('source_credential', 'scm_app_registration', 'scm_connection', 'scm_repository',
            'notification_target', 'notification_defaults', 'slack_workspace_integration', 'oidc_registration') THEN
            project_id IS NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN target_kind IN ('notification_subscription', 'build', 'execution_job', 'artifact', 'managed_image_version',
            'application_release', 'job', 'directory_mapping') THEN
            project_id IS NOT NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN target_kind = 'directory_evidence' THEN
            project_id IS NOT NULL AND target_principal_id IS NOT NULL AND credential_id IS NULL
        ELSE FALSE END) IS TRUE) NOT VALID,
    ADD CONSTRAINT audit_iam_metadata_check CHECK ((CASE
        WHEN operation = 'oidc_registration.pin' OR target_kind = 'oidc_registration' THEN
            target_kind = 'oidc_registration' AND operation = 'oidc_registration.pin' AND outcome = 'success'
            AND audience = 'system' AND actor_origin = 'system'
            AND metadata->>'registration_id' ~ '^[a-z0-9][a-z0-9_-]{0,62}$'
            AND metadata = jsonb_build_object('registration_id', metadata->>'registration_id')
        WHEN operation IN ('human_user.oidc_approve', 'human_user.oidc_revoke') THEN
            target_kind = 'principal' AND outcome = 'success' AND audience = 'system'
            AND (actor_origin = 'oidc' OR (actor_origin = 'bootstrap' AND operation = 'human_user.oidc_approve'))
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
DO $$
BEGIN
    RAISE EXCEPTION 'migration 71 cannot be reversed automatically; use a forward fix';
END;
$$;
-- +goose StatementEnd