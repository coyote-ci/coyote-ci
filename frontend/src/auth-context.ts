import { createContext, useContext } from "react";
import type { QueryClient } from "@tanstack/react-query";
import type {
  AuthConfigResponse,
  AuthProviderOption,
  MeResponse,
} from "./types/identity";

export type AuthStatus =
  "loading" | "authenticated" | "unauthenticated" | "error";

export interface AuthContextValue {
  currentUser: MeResponse["user"] | null;
  authMode: AuthConfigResponse["auth_mode"] | MeResponse["auth_mode"] | null;
  authMethod?: MeResponse["auth_method"];
  authStatus: AuthStatus;
  error: Error | null;
  isGlobalAdmin: boolean;
  loginAvailable: boolean;
  loginProviders?: AuthProviderOption[];
  login: () => void;
  loginWithProvider?: (providerID: string) => void;
  logout: () => Promise<void>;
  refreshCurrentUser: (options?: { sessionInvalidated: true }) => Promise<void>;
}

export const AuthContext = createContext<AuthContextValue | null>(null);

const cacheSessions = new WeakMap<QueryClient, symbol>();

export function captureAuthCacheSession(client: QueryClient) {
  const session = cacheSessions.get(client);
  return () => cacheSessions.get(client) === session;
}

export function retireAuthCacheSession(client: QueryClient) {
  cacheSessions.set(client, Symbol());
}

export function canReadAudit(auth: AuthContextValue): boolean {
  return (
    auth.authStatus === "authenticated" &&
    auth.currentUser?.status === "active" &&
    ((auth.authMode === "oidc" && auth.authMethod === "oidc") ||
      (auth.authMode === "header" && auth.authMethod === "header"))
  );
}

export function canReadSystemAudit(auth: AuthContextValue): boolean {
  return canReadAudit(auth) && auth.isGlobalAdmin;
}

export function canAdministerNativeOIDC(auth: AuthContextValue): boolean {
  return (
    canManageServiceAccounts(auth) && auth.currentUser?.status === "active"
  );
}

export const canManageDirectoryGroups = canAdministerNativeOIDC;

export function isLocalRecoverySession(auth: AuthContextValue): boolean {
  return (
    auth.authStatus === "authenticated" && auth.authMethod === "local_recovery"
  );
}

export function canAdministerLocalRecovery(auth: AuthContextValue): boolean {
  return (
    isLocalRecoverySession(auth) &&
    auth.authMode === "oidc" &&
    auth.isGlobalAdmin &&
    auth.currentUser?.status === "active"
  );
}

export function canManageAuthenticationProviders(
  auth: AuthContextValue,
): boolean {
  return canAdministerNativeOIDC(auth) || canAdministerLocalRecovery(auth);
}

export function canManageServiceAccounts(auth: AuthContextValue): boolean {
  return (
    auth.authStatus === "authenticated" &&
    auth.authMode === "oidc" &&
    auth.authMethod === "oidc" &&
    auth.isGlobalAdmin &&
    auth.currentUser !== null
  );
}

export function useAuth(): AuthContextValue {
  const context = useContext(AuthContext);
  if (!context) {
    throw new Error("useAuth must be used within an AuthProvider");
  }
  return context;
}
