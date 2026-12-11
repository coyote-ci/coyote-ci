-- +goose Up
ALTER TABLE build_jobs ADD COLUMN diagnostic_json JSONB;

-- +goose Down
ALTER TABLE build_jobs DROP COLUMN diagnostic_json;