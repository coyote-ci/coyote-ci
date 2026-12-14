import { createContext, useContext } from "react";
import type { AuthConfigResponse, MeResponse } from "./types/identity";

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
  login: () => void;
  logout: () => Promise<void>;
  refreshCurrentUser: (options?: { sessionInvalidated: true }) => Promise<void>;
}

export const AuthContext = createContext<AuthContextValue | null>(null);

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
