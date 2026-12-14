-- +goose Up
CREATE TABLE oidc_login_requests (
    state_digest BYTEA PRIMARY KEY CHECK (octet_length(state_digest) = 32),
    browser_digest BYTEA NOT NULL CHECK (octet_length(browser_digest) = 32),
    registration_id TEXT NOT NULL REFERENCES oidc_registrations(id),
    callback_uri TEXT NOT NULL,
    revision BYTEA NOT NULL CHECK (octet_length(revision) = 32),
    nonce TEXT NOT NULL,
    pkce_verifier TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX oidc_login_requests_expiry_idx ON oidc_login_requests (expires_at);

-- +goose Down
DROP TABLE oidc_login_requests;