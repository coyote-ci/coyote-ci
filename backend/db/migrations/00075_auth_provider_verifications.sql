-- +goose Up
CREATE TABLE auth_provider_verifications (
    id UUID PRIMARY KEY,
    administrator_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    auth_generation BIGINT NOT NULL CHECK (auth_generation > 0),
    expected_revision BIGINT NOT NULL CHECK (expected_revision >= 0),
    effective_revision BYTEA NOT NULL CHECK (octet_length(effective_revision) = 32),
    operation JSONB NOT NULL,
    replacements JSONB NOT NULL,
    results JSONB NOT NULL DEFAULT '{}',
    expires_at TIMESTAMPTZ NOT NULL DEFAULT (statement_timestamp() + INTERVAL '15 minutes')
);

CREATE INDEX auth_provider_verifications_expiry_idx ON auth_provider_verifications (expires_at);

ALTER TABLE oidc_login_requests
    ALTER COLUMN registration_id DROP NOT NULL,
    ADD COLUMN verification_id UUID REFERENCES auth_provider_verifications(id) ON DELETE CASCADE,
    ADD COLUMN candidate_registration_id TEXT,
    ADD COLUMN candidate_endpoints BYTEA,
    ADD CONSTRAINT oidc_login_request_purpose_check CHECK (
        (registration_id IS NOT NULL AND verification_id IS NULL AND candidate_registration_id IS NULL AND candidate_endpoints IS NULL)
        OR (registration_id IS NULL AND verification_id IS NOT NULL AND candidate_registration_id IS NOT NULL
            AND candidate_endpoints IS NOT NULL AND octet_length(candidate_endpoints) = 32)
    );

CREATE UNIQUE INDEX oidc_login_candidate_provider_idx
    ON oidc_login_requests (verification_id, candidate_registration_id) WHERE verification_id IS NOT NULL;

-- +goose Down
DELETE FROM oidc_login_requests WHERE verification_id IS NOT NULL;
ALTER TABLE oidc_login_requests
    DROP CONSTRAINT oidc_login_request_purpose_check,
    DROP COLUMN candidate_endpoints,
    DROP COLUMN candidate_registration_id,
    DROP COLUMN verification_id,
    ALTER COLUMN registration_id SET NOT NULL;
DROP TABLE auth_provider_verifications;