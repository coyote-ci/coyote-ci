-- +goose Up
ALTER TABLE principals ADD CONSTRAINT principals_recovery_state_key UNIQUE (id, kind, status, global_role);
ALTER TABLE users ADD CONSTRAINT users_recovery_binding_key UNIQUE (id, oidc_issuer, oidc_subject);
ALTER TABLE oidc_registrations ADD CONSTRAINT oidc_registrations_recovery_issuer_key UNIQUE (id, issuer);

CREATE TABLE auth_provider_recovery (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    user_id UUID NOT NULL,
    kind TEXT GENERATED ALWAYS AS ('human'::text) STORED,
    status TEXT GENERATED ALWAYS AS ('active'::text) STORED,
    global_role TEXT GENERATED ALWAYS AS ('admin'::text) STORED,
    registration_id TEXT NOT NULL,
    registration_issuer TEXT NOT NULL,
    binding_issuer TEXT NOT NULL,
    binding_subject TEXT NOT NULL,
    CHECK (binding_issuer = registration_issuer OR
           (registration_issuer = 'https://accounts.google.com' AND binding_issuer = 'accounts.google.com')),
    CONSTRAINT auth_provider_recovery_principal_fkey FOREIGN KEY (user_id, kind, status, global_role)
        REFERENCES principals (id, kind, status, global_role),
    CONSTRAINT auth_provider_recovery_binding_fkey FOREIGN KEY (user_id, binding_issuer, binding_subject)
        REFERENCES users (id, oidc_issuer, oidc_subject),
    CONSTRAINT auth_provider_recovery_registration_fkey FOREIGN KEY (registration_id, registration_issuer)
        REFERENCES oidc_registrations (id, issuer)
);

ALTER TABLE audit_events ADD CONSTRAINT audit_auth_provider_recovery_check CHECK (
    operation <> 'human_user.recovery_designate' OR (
        target_kind = 'principal' AND target_principal_id IS NOT NULL AND
        actor_origin = 'system' AND audience = 'system' AND outcome = 'success' AND metadata = '{}'
    )
) NOT VALID;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    RAISE EXCEPTION 'migration 74 cannot be reversed automatically; use a forward fix';
END $$;
-- +goose StatementEnd