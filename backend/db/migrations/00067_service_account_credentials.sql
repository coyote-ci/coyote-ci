-- +goose Up
CREATE TABLE service_account_credentials (
    id UUID PRIMARY KEY,
    service_account_id UUID NOT NULL REFERENCES service_accounts (id),
    name TEXT NOT NULL CHECK (char_length(name) BETWEEN 1 AND 120 AND name !~ '^[[:space:]]*$'),
    secret_hash TEXT NOT NULL UNIQUE CHECK (secret_hash ~ '^[a-f0-9]{64}$'),
    display_prefix TEXT NOT NULL CHECK (display_prefix ~ '^coyote_sa_[A-Za-z0-9_-]{8}$'),
    scopes TEXT[] NOT NULL CHECK (scopes IN (ARRAY['build:read'], ARRAY['artifact:read'], ARRAY['artifact:read','build:read'])),
    created_at TIMESTAMPTZ NOT NULL CHECK (isfinite(created_at)),
    expires_at TIMESTAMPTZ NOT NULL CHECK (isfinite(expires_at) AND expires_at > created_at),
    last_used_at TIMESTAMPTZ CHECK (isfinite(last_used_at) AND last_used_at >= created_at AND last_used_at < expires_at),
    revoked_at TIMESTAMPTZ CHECK (isfinite(revoked_at) AND revoked_at >= created_at),
    issued_by_principal_id UUID NOT NULL
);

CREATE INDEX service_account_credentials_owner_listing_idx ON service_account_credentials (service_account_id, created_at DESC, id);

ALTER TABLE audit_events DROP CONSTRAINT audit_service_account_metadata_check,
    ADD CONSTRAINT audit_service_account_metadata_check CHECK (
        operation NOT LIKE 'service_account.%' OR CASE operation
        WHEN 'service_account.update' THEN
            metadata - ARRAY['display_name_changed', 'description_changed'] = '{}'::jsonb
            AND (NOT metadata ? 'display_name_changed' OR jsonb_typeof(metadata->'display_name_changed') = 'boolean')
            AND (NOT metadata ? 'description_changed' OR jsonb_typeof(metadata->'description_changed') = 'boolean')
        WHEN 'service_account.credential.issue' THEN
            credential_id IS NOT NULL AND metadata ?& ARRAY['scopes', 'expires_at']
            AND metadata - ARRAY['scopes', 'expires_at'] = '{}'::jsonb
            AND metadata->'scopes' IN ('["build:read"]'::jsonb, '["artifact:read"]'::jsonb, '["artifact:read","build:read"]'::jsonb)
            AND jsonb_typeof(metadata->'expires_at') = 'string'
            AND metadata->>'expires_at' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?Z$'
        WHEN 'service_account.credential.revoke' THEN credential_id IS NOT NULL AND metadata = '{}'::jsonb
        WHEN 'service_account.disable' THEN metadata = '{}'::jsonb OR (
            metadata ? 'revoked_credential_count' AND metadata - 'revoked_credential_count' = '{}'::jsonb
            AND jsonb_typeof(metadata->'revoked_credential_count') = 'number'
            AND metadata->>'revoked_credential_count' ~ '^[0-9]{1,19}$'
        )
        ELSE metadata = '{}'::jsonb END
    );

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'migration 67 cannot be reversed automatically; use a forward fix or restore a verified backup with compatible binaries';
END;
$$;
-- +goose StatementEnd