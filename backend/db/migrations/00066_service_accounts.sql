-- +goose Up
ALTER TABLE principals DROP CONSTRAINT principals_kind_check,
    ADD CONSTRAINT principals_kind_check CHECK (kind IN ('human', 'service_account')),
    ADD CONSTRAINT principals_service_account_role_check CHECK (kind <> 'service_account' OR global_role = 'user'),
    ADD COLUMN service_account_profile_id UUID GENERATED ALWAYS AS (CASE WHEN kind = 'service_account' THEN id END) STORED UNIQUE;

CREATE TABLE service_accounts (
    id UUID PRIMARY KEY REFERENCES principals (service_account_profile_id),
    slug TEXT NOT NULL CONSTRAINT service_accounts_slug_key UNIQUE CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(slug) <= 63),
    display_name TEXT NOT NULL CHECK (char_length(display_name) BETWEEN 1 AND 120 AND btrim(display_name) <> ''),
    description TEXT CHECK (char_length(description) <= 1000),
    created_by_principal_id UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

ALTER TABLE principals ADD CONSTRAINT principals_service_account_profile_fkey
    FOREIGN KEY (service_account_profile_id) REFERENCES service_accounts (id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE audit_events (
    id UUID PRIMARY KEY,
    actor_principal_id UUID NOT NULL,
    target_principal_id UUID NOT NULL,
    operation TEXT NOT NULL CHECK (operation ~ '^[a-z][a-z0-9_.]{0,99}$'),
    outcome TEXT NOT NULL CHECK (outcome IN ('success', 'denied', 'failure')),
    occurred_at TIMESTAMPTZ NOT NULL,
    request_id TEXT NOT NULL CHECK (char_length(request_id) BETWEEN 1 AND 128),
    project_id UUID,
    credential_id UUID,
    metadata JSONB NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(metadata) = 'object' AND octet_length(metadata::text) <= 1024),
    CONSTRAINT audit_service_account_metadata_check CHECK (
        operation NOT LIKE 'service_account.%' OR CASE WHEN operation = 'service_account.update' THEN
            metadata - ARRAY['display_name_changed', 'description_changed'] = '{}'::jsonb
            AND (NOT metadata ? 'display_name_changed' OR jsonb_typeof(metadata->'display_name_changed') = 'boolean')
            AND (NOT metadata ? 'description_changed' OR jsonb_typeof(metadata->'description_changed') = 'boolean')
        ELSE metadata = '{}'::jsonb END
    )
);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'migration 66 cannot be reversed automatically; use a forward fix or restore a verified backup with compatible binaries';
END;
$$;
-- +goose StatementEnd