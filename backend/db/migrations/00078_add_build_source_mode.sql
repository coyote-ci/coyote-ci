-- +goose Up

ALTER TABLE builds
    ADD COLUMN source_mode TEXT,
    ADD CONSTRAINT builds_source_mode_check CHECK (
        source_mode IS NULL
        OR (source_mode = 'url_only' AND registered_repository_id IS NULL)
        OR (source_mode = 'registered_scm' AND registered_repository_id IS NOT NULL)
    );

-- +goose Down

ALTER TABLE builds
    DROP CONSTRAINT builds_source_mode_check,
    DROP COLUMN source_mode;