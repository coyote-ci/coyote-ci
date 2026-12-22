-- +goose Up
ALTER TABLE scm_project_connection_grants
    ADD COLUMN incarnation_id UUID NOT NULL DEFAULT gen_random_uuid();

-- +goose Down
ALTER TABLE scm_project_connection_grants DROP COLUMN incarnation_id;