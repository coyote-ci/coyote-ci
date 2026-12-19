export type GlobalRole = "admin" | "user";
export type HumanStatus = "active" | "inactive";
export type ProjectMemberRole = "owner" | "maintainer" | "viewer";

export interface User {
  id: string;
  email: string;
  display_name?: string | null;
  global_role: GlobalRole;
  status: HumanStatus;
  created_at?: string;
  updated_at?: string;
}

export interface UserListResponse {
  users: User[];
}

export interface MeResponse {
  auth_mode: "disabled" | "header" | "oidc";
  auth_method?: "header" | "oidc" | "api_token" | "local_recovery";
  email_verified: boolean | null;
  user: Omit<User, "status"> & { status?: HumanStatus };
}

export interface AuthConfigResponse {
  auth_mode: "disabled" | "header" | "oidc";
  login_url: string | null;
  providers?: AuthProviderOption[];
}

export interface AuthProviderOption {
  id: string;
  label: string;
  login_url: string;
}

export interface APIToken {
  id: string;
  name: string;
  scopes: APITokenScope[];
  token_prefix: string;
  expires_at?: string;
  last_used_at?: string;
  created_at: string;
  revoked_at?: string;
}

export type APITokenScope =
  | "project:read"
  | "build:read"
  | "build:logs"
  | "build:run"
  | "build:cancel"
  | "artifact:read"
  | "version:assign"
  | "channel:promote";

export interface APITokenListResponse {
  tokens: APIToken[];
}

export interface CreatedAPIToken extends APIToken {
  token: string;
}

export interface CreateAPITokenRequest {
  name: string;
  expires_at?: string;
  scopes: APITokenScope[];
}

export interface CreateUserRequest {
  email: string;
  display_name?: string;
  global_role?: GlobalRole;
}

export interface UpdateUserRequest {
  display_name?: string | null;
  global_role?: GlobalRole;
}

export interface ProjectMember {
  project_id: string;
  user_id: string;
  email?: string;
  display_name?: string | null;
  status?: HumanStatus;
  role: ProjectMemberRole;
  created_at: string;
  updated_at: string;
}

export interface ProjectMemberListResponse {
  members: ProjectMember[];
}

export interface UpsertProjectMemberRequest {
  role: ProjectMemberRole;
}
