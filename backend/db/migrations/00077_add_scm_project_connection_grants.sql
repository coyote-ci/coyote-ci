-- +goose Up
CREATE TABLE scm_project_connection_grants (
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    connection_id UUID NOT NULL REFERENCES scm_connections(id) ON DELETE RESTRICT,
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (project_id, connection_id)
);

CREATE INDEX scm_project_connection_grants_connection_idx
    ON scm_project_connection_grants (connection_id, project_id);

-- +goose StatementBegin
DO $$
DECLARE
    target_check TEXT;
    operation_check TEXT;
BEGIN
    SELECT pg_get_expr(conbin, conrelid) INTO STRICT target_check FROM pg_constraint
        WHERE conrelid = 'audit_events'::regclass AND conname = 'audit_target_check';
    SELECT pg_get_expr(conbin, conrelid) INTO STRICT operation_check FROM pg_constraint
        WHERE conrelid = 'audit_events'::regclass AND conname = 'audit_resource_operation_check';

    EXECUTE format($check$
        ALTER TABLE audit_events
            DROP CONSTRAINT audit_target_check,
            DROP CONSTRAINT audit_resource_operation_check,
            ADD CONSTRAINT audit_target_check CHECK ((CASE WHEN target_kind = 'scm_project_connection_grant'
                THEN project_id IS NOT NULL AND target_principal_id IS NULL AND credential_id IS NULL
                ELSE (%s) END) IS TRUE) NOT VALID,
            ADD CONSTRAINT audit_resource_operation_check CHECK ((CASE
                WHEN target_kind = 'scm_project_connection_grant'
                    OR operation IN ('scm_project_connection_grant.grant', 'scm_project_connection_grant.revoke')
                THEN target_kind = 'scm_project_connection_grant'
                    AND operation IN ('scm_project_connection_grant.grant', 'scm_project_connection_grant.revoke')
                    AND audience = 'system' AND outcome = 'success' AND actor_origin <> 'legacy'
                ELSE (%s) END) IS TRUE) NOT VALID
    $check$, target_check, operation_check);
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    RAISE EXCEPTION 'migration 77 cannot be reversed automatically; use a forward fix';
END $$;
-- +goose StatementEnd