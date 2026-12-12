-- +goose Up
LOCK TABLE users, project_memberships IN ACCESS EXCLUSIVE MODE;

CREATE TABLE principals (
    id UUID PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind = 'human'),
    global_role TEXT NOT NULL CHECK (global_role IN ('admin', 'user')),
    status TEXT NOT NULL CHECK (status IN ('active', 'inactive')),
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    human_profile_id UUID GENERATED ALWAYS AS (CASE WHEN kind = 'human' THEN id END) STORED UNIQUE,
    CONSTRAINT principals_human_profile_fkey FOREIGN KEY (human_profile_id)
        REFERENCES users (id) DEFERRABLE INITIALLY DEFERRED
);

INSERT INTO principals (id, kind, global_role, status, created_at, updated_at)
SELECT id, 'human', global_role, 'active', created_at, updated_at FROM users;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM users FULL JOIN principals USING (id)
        WHERE users.id IS NULL OR principals.id IS NULL
            OR (users.global_role, users.created_at, users.updated_at)
                IS DISTINCT FROM (principals.global_role, principals.created_at, principals.updated_at)
    ) THEN
        RAISE EXCEPTION 'human principal backfill did not preserve existing users';
    END IF;
END;
$$;
-- +goose StatementEnd

SET CONSTRAINTS principals_human_profile_fkey IMMEDIATE;
ALTER TABLE users ADD CONSTRAINT users_human_principal_fkey FOREIGN KEY (id)
    REFERENCES principals (human_profile_id) ON DELETE CASCADE;

ALTER TABLE project_memberships DROP CONSTRAINT project_memberships_user_id_fkey;
ALTER TABLE project_memberships RENAME COLUMN user_id TO principal_id;
ALTER TABLE project_memberships ADD CONSTRAINT project_memberships_principal_id_fkey
    FOREIGN KEY (principal_id) REFERENCES principals (id) ON DELETE CASCADE;
ALTER INDEX idx_project_memberships_user_id RENAME TO idx_project_memberships_principal_id;

ALTER TABLE users DROP COLUMN global_role;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'migration 65 cannot be reversed automatically; use a forward fix or restore a verified backup with compatible binaries';
END;
$$;
-- +goose StatementEnd