export interface AuthProviderSettings {
  id: string;
  label: string;
  kind: "oidc" | "github";
  client_id: string;
  issuer?: string;
  scopes?: string[];
  google_hosted_domain?: string;
  directory_tenant_id?: string;
}

export type ManagedAuthProvider = AuthProviderSettings & {
  callback_url?: string;
};

export interface ManagedAuthProviderCatalog {
  providers: ManagedAuthProvider[];
  default_provider_id?: string;
  owner: "application" | "deployment";
  mode: "application" | "deployment" | "recovery";
  revision: number | null;
  can_write: boolean;
  activation_only: boolean;
}

export interface ManagedAuthProviderRevision {
  revision: number;
  created_at: string;
  providers: ManagedAuthProvider[];
}

export type AuthProviderCredential =
  | { action: "keep"; client_secret?: never }
  | { action: "replace"; client_secret: string };

export interface AuthProviderRecoveryTarget {
  user_id: string;
  registration_id: string;
  issuer: string;
  subject: string;
}

export type AuthProviderCandidate = {
  expected_revision: number;
  credentials?: Record<string, AuthProviderCredential>;
} & (
  | { kind: "activate_catalog"; providers: AuthProviderSettings[] }
  | { kind: "upsert_provider"; provider: AuthProviderSettings }
  | { kind: "restore_revision"; historical_revision: number }
  | {
      kind: "repair_catalog";
      providers: AuthProviderSettings[];
      target: AuthProviderRecoveryTarget;
    }
);

export type AuthProviderCommand = { expected_revision: number } & (
  | { kind: "publish_verified"; verification_id: string }
  | { kind: "reorder"; provider_ids: string[] }
  | { kind: "retire"; provider_id: string }
);

export type ProviderProof = "pending" | "verified" | "failed" | "expired";

export interface AuthProviderVerification {
  id: string;
  expected_revision: number;
  expires_at: string;
  state: ProviderProof | "stale";
  providers: Record<string, ProviderProof>;
  admin_match_required: boolean;
  admin_match_satisfied: boolean;
  publication_eligible: boolean;
}
