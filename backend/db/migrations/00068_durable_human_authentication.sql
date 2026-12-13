-- +goose Up
ALTER TABLE users
    ADD COLUMN auth_generation BIGINT NOT NULL DEFAULT 1 CHECK (auth_generation > 0),
    ADD COLUMN oidc_issuer TEXT,
    ADD COLUMN oidc_subject TEXT,
    ADD CONSTRAINT users_oidc_binding_check CHECK (
        (oidc_issuer IS NULL AND oidc_subject IS NULL) OR
        (oidc_issuer IS NOT NULL AND oidc_subject IS NOT NULL AND
            btrim(oidc_issuer) <> '' AND btrim(oidc_subject) <> '')
    ),
    ADD CONSTRAINT users_oidc_binding_key UNIQUE (oidc_issuer, oidc_subject);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'migration 68 cannot be reversed automatically; use a forward fix';
END;
$$;
-- +goose StatementEnd