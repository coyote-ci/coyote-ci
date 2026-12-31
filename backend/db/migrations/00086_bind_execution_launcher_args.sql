-- +goose Up
ALTER TABLE execution_attempt_evidence ADD COLUMN launcher_args_digest TEXT NOT NULL DEFAULT ''
    CHECK (launcher_args_digest = '' OR (backend = 'kubernetes' AND launcher_args_digest ~ '^[0-9a-f]{64}$'));

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    LOCK TABLE execution_attempt_evidence IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM execution_attempt_evidence WHERE launcher_args_digest <> '') THEN
        RAISE EXCEPTION 'execution launcher argument binding has been used; use a forward fix';
    END IF;
    ALTER TABLE execution_attempt_evidence DROP COLUMN launcher_args_digest;
END;
$$;
-- +goose StatementEnd