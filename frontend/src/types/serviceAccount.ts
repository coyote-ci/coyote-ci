export interface ServiceAccount {
  id: string;
  slug: string;
  display_name: string;
  description: string | null;
  status: "active" | "inactive";
  created_by_principal_id: string;
  created_at: string;
  updated_at: string;
}

export interface ServiceAccountProjectGrant {
  project_id: string;
  role: "viewer";
  created_at: string;
  updated_at: string;
}

export interface ServiceAccountDetail extends ServiceAccount {
  project_grants: ServiceAccountProjectGrant[];
}

export interface CreateServiceAccountRequest {
  slug: string;
  display_name: string;
  description?: string;
}

export interface UpdateServiceAccountRequest {
  display_name?: string;
  description?: string | null;
}

export interface GrantServiceAccountProjectRequest {
  role: "viewer";
}

export type ServiceAccountCredentialScope = "build:read" | "artifact:read";

export interface ServiceAccountCredential {
  id: string;
  service_account_id: string;
  name: string;
  display_prefix: string;
  scopes: ServiceAccountCredentialScope[];
  issued_by_principal_id: string;
  created_at: string;
  expires_at: string;
  last_used_at: string | null;
  revoked_at: string | null;
}

export interface IssueServiceAccountCredentialRequest {
  name: string;
  scopes: ServiceAccountCredentialScope[];
  expires_at?: string;
}

export interface IssuedServiceAccountCredential {
  credential: ServiceAccountCredential;
  secret: string;
}
