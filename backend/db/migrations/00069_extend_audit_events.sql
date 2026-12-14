-- +goose Up
ALTER TABLE audit_events
    ALTER COLUMN actor_principal_id DROP NOT NULL,
    ALTER COLUMN target_principal_id DROP NOT NULL,
    ADD COLUMN actor_kind TEXT,
    ADD COLUMN actor_origin TEXT,
    ADD COLUMN actor_credential_id UUID,
    ADD COLUMN target_kind TEXT,
    ADD COLUMN target_id UUID,
    ADD COLUMN audience TEXT;

UPDATE audit_events SET
    actor_origin = 'legacy',
    target_kind = CASE WHEN credential_id IS NOT NULL THEN 'credential'
        WHEN project_id IS NOT NULL AND operation IN ('service_account.grant', 'service_account.remove_grant') THEN 'project_membership'
        ELSE 'principal' END,
    target_id = COALESCE(credential_id, target_principal_id),
    audience = CASE WHEN outcome = 'success' AND project_id IS NOT NULL AND credential_id IS NULL
        AND operation IN ('service_account.grant', 'service_account.remove_grant')
        THEN 'project' ELSE 'system' END;

ALTER TABLE audit_events
    ALTER COLUMN actor_origin SET NOT NULL,
    ALTER COLUMN target_kind SET NOT NULL,
    ALTER COLUMN target_id SET NOT NULL,
    ALTER COLUMN audience SET NOT NULL,
    ADD CONSTRAINT audit_actor_check CHECK ((CASE actor_origin
        WHEN 'legacy' THEN actor_kind IS NULL AND actor_principal_id IS NOT NULL AND actor_credential_id IS NULL
        WHEN 'oidc' THEN actor_kind = 'human' AND actor_principal_id IS NOT NULL AND actor_credential_id IS NULL
        WHEN 'trusted_header' THEN actor_kind = 'human' AND actor_principal_id IS NOT NULL AND actor_credential_id IS NULL
        WHEN 'human_pat' THEN actor_kind = 'human' AND actor_principal_id IS NOT NULL AND actor_credential_id IS NOT NULL
        WHEN 'machine_credential' THEN actor_kind = 'service_account' AND actor_principal_id IS NOT NULL AND actor_credential_id IS NOT NULL
        WHEN 'bootstrap' THEN actor_kind IS NULL AND actor_principal_id IS NULL AND actor_credential_id IS NULL
        WHEN 'auth_disabled' THEN actor_kind IS NULL AND actor_principal_id IS NULL AND actor_credential_id IS NULL
        WHEN 'system' THEN actor_kind IS NULL AND actor_principal_id IS NULL AND actor_credential_id IS NULL
        ELSE FALSE END) IS TRUE),
    ADD CONSTRAINT audit_target_check CHECK ((CASE target_kind
        WHEN 'principal' THEN target_id = target_principal_id AND credential_id IS NULL
        WHEN 'credential' THEN target_id = credential_id AND target_principal_id IS NOT NULL
        WHEN 'project_membership' THEN target_id = target_principal_id AND project_id IS NOT NULL AND credential_id IS NULL
        WHEN 'project' THEN target_id = project_id AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'source_credential' THEN project_id IS NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'scm_app_registration' THEN project_id IS NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'scm_connection' THEN project_id IS NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'scm_repository' THEN project_id IS NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'notification_subscription' THEN project_id IS NOT NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'notification_target' THEN project_id IS NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'notification_defaults' THEN project_id IS NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'slack_workspace_integration' THEN project_id IS NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'build' THEN project_id IS NOT NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'execution_job' THEN project_id IS NOT NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'artifact' THEN project_id IS NOT NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'managed_image_version' THEN project_id IS NOT NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'application_release' THEN project_id IS NOT NULL AND target_principal_id IS NULL AND credential_id IS NULL
        WHEN 'job' THEN project_id IS NOT NULL AND target_principal_id IS NULL AND credential_id IS NULL
        ELSE FALSE END) IS TRUE),
    ADD CONSTRAINT audit_audience_check CHECK (audience = 'system' OR (
        audience = 'project' AND project_id IS NOT NULL AND outcome = 'success' AND credential_id IS NULL
        AND operation IN ('service_account.grant', 'service_account.remove_grant',
            'project_membership.grant', 'project_membership.change_role', 'project_membership.remove',
            'project.create', 'project.update', 'notification_subscription.create',
            'notification_subscription.update', 'notification_subscription.delete', 'build.cancel', 'build.replay', 'execution_job.retry',
            'artifact.assign_version', 'artifact.promote_channel', 'managed_image_version.assign_version', 'application_release.promote_stable',
            'job.create', 'job.update', 'job.delete'))),
    ADD CONSTRAINT audit_resource_operation_check CHECK (
        CASE WHEN operation IN ('project.create', 'project.update', 'project.delete') AND actor_origin <> 'legacy' THEN
            target_kind = 'project' AND outcome = 'success'
            AND audience = CASE WHEN operation = 'project.delete' THEN 'system' ELSE 'project' END
        WHEN operation IN ('source_credential.create', 'source_credential.update', 'source_credential.delete') AND actor_origin <> 'legacy' THEN
            target_kind = 'source_credential' AND outcome = 'success' AND audience = 'system'
        WHEN operation IN ('scm_app_registration.create', 'scm_connection.create', 'scm_connection.update', 'scm_repository.create', 'scm_repository.refresh',
            'notification_target.create', 'notification_target.update', 'notification_target.delete', 'notification_defaults.update',
            'slack_workspace_integration.connect', 'slack_workspace_integration.update', 'slack_workspace_integration.disconnect')
            AND actor_origin <> 'legacy' THEN target_kind = split_part(operation, '.', 1) AND outcome = 'success' AND audience = 'system'
        WHEN operation IN ('notification_subscription.create', 'notification_subscription.update', 'notification_subscription.delete',
            'build.cancel', 'build.replay', 'execution_job.retry', 'artifact.assign_version', 'artifact.promote_channel',
            'managed_image_version.assign_version', 'application_release.promote_stable', 'job.create', 'job.update', 'job.delete')
            AND actor_origin <> 'legacy' THEN target_kind = split_part(operation, '.', 1) AND outcome = 'success' AND audience = 'project'
        ELSE target_kind NOT IN ('project', 'source_credential', 'scm_app_registration', 'scm_connection', 'scm_repository',
            'notification_subscription', 'notification_target', 'notification_defaults', 'slack_workspace_integration', 'build', 'execution_job',
            'artifact', 'managed_image_version', 'application_release', 'job') END),
    ADD CONSTRAINT audit_iam_metadata_check CHECK ((CASE
        WHEN actor_origin = 'legacy' OR operation LIKE 'service_account.%' THEN TRUE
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
        ELSE metadata = '{}' END) IS TRUE);

CREATE INDEX audit_events_keyset_idx ON audit_events (occurred_at DESC, id DESC);
CREATE INDEX audit_events_project_keyset_idx ON audit_events (project_id, occurred_at DESC, id DESC)
    WHERE audience = 'project';

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'migration 69 cannot be reversed automatically; use a forward fix';
END;
$$;
-- +goose StatementEnd