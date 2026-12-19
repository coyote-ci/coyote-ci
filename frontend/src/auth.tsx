import { useCallback, useLayoutEffect, useMemo, type ReactNode } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { APIError, getAuthConfig, getMe, logoutSession } from "./api";
import type { MeResponse } from "./types/identity";
import {
  AuthContext,
  retireAuthCacheSession,
  type AuthContextValue,
  type AuthStatus,
} from "./auth-context";

const authConfigKey = ["auth-config"] as const;
const currentUserKey = ["me", "auth-provider"] as const;
const oidcLoginPath = /^\/auth\/login(?:\/[a-z0-9][a-z0-9._-]*)?$/;
const localRecoveryLoginPath = "/auth/recovery/login";

export function AuthProvider({
  children,
  navigate = (url: string) => window.location.assign(url),
}: {
  children: ReactNode;
  navigate?: (url: string) => void;
}) {
  const queryClient = useQueryClient();
  const {
    data: authConfig,
    isError: isAuthConfigError,
    isPending: isAuthConfigPending,
    refetch: refetchAuthConfig,
  } = useQuery({
    queryKey: authConfigKey,
    queryFn: getAuthConfig,
    retry: false,
  });

  const {
    data,
    error: queryError,
    isError,
    isPending,
    refetch,
  } = useQuery<MeResponse | null>({
    queryKey: currentUserKey,
    queryFn: getMe,
    retry: false,
  });

  const { authMode, authStatus, currentUser, error, loginUrl } = useMemo(() => {
    if (isAuthConfigPending) {
      return {
        authMode: null,
        authStatus: "loading" as const,
        currentUser: null,
        error: null,
        loginUrl: null,
      };
    }

    if (isAuthConfigError) {
      return {
        authMode: null,
        authStatus: "error" as const,
        currentUser: null,
        error: new Error("Authentication configuration is unavailable."),
        loginUrl: null,
      };
    }

    const nextAuthMode = authConfig?.auth_mode ?? null;
    const configuredLogin = authConfig?.login_url;
    const nextLoginURL =
      nextAuthMode === "oidc" &&
      authConfig?.providers === undefined &&
      configuredLogin &&
      (oidcLoginPath.test(configuredLogin) ||
        configuredLogin === localRecoveryLoginPath)
        ? configuredLogin
        : null;
    const nextError =
      queryError instanceof APIError && queryError.status === 401
        ? null
        : queryError instanceof Error
          ? queryError
          : queryError
            ? new Error(String(queryError))
            : null;
    const nextAuthStatus: AuthStatus = isPending
      ? "loading"
      : isError
        ? queryError instanceof APIError && queryError.status === 401
          ? "unauthenticated"
          : "error"
        : data === null
          ? "unauthenticated"
          : "authenticated";

    return {
      authMode:
        nextAuthStatus === "authenticated"
          ? (data?.auth_mode ?? nextAuthMode)
          : nextAuthMode,
      authStatus: nextAuthStatus,
      currentUser:
        nextAuthStatus === "authenticated" ? (data?.user ?? null) : null,
      error: nextError,
      loginUrl: nextLoginURL,
    };
  }, [
    authConfig,
    data,
    isAuthConfigError,
    isAuthConfigPending,
    isError,
    isPending,
    queryError,
  ]);

  useLayoutEffect(() => {
    if (authStatus !== "unauthenticated") return;
    retireAuthCacheSession(queryClient);
    queryClient.removeQueries({
      predicate: ({ queryKey }) =>
        queryKey[0] !== authConfigKey[0] &&
        !(
          queryKey[0] === currentUserKey[0] && queryKey[1] === currentUserKey[1]
        ),
    });
    queryClient.getMutationCache().clear();
  }, [authStatus, queryClient]);

  const refreshCurrentUser = useCallback(
    async (options?: { sessionInvalidated: true }) => {
      if (options?.sessionInvalidated) {
        retireAuthCacheSession(queryClient);
        await queryClient.cancelQueries();
        queryClient.setQueryData<MeResponse | null>(currentUserKey, null);
        return;
      }
      await Promise.all([refetchAuthConfig(), refetch()]);
    },
    [queryClient, refetch, refetchAuthConfig],
  );

  const loginProviders = useMemo(() => {
    if (authMode !== "oidc" || isAuthConfigError) return [];
    return (authConfig?.providers ?? []).filter(
      ({ id, login_url: url }) =>
        oidcLoginPath.test(url) &&
        (url === "/auth/login" || url === `/auth/login/${id}`),
    );
  }, [authMode, isAuthConfigError, authConfig]);

  const login = useCallback(() => {
    const destination =
      loginProviders.length === 1 ? loginProviders[0].login_url : loginUrl;
    if (destination) navigate(destination);
  }, [loginProviders, loginUrl, navigate]);

  const loginWithProvider = useCallback(
    (providerID: string) => {
      const provider = loginProviders.find(({ id }) => id === providerID);
      if (provider) navigate(provider.login_url);
    },
    [loginProviders, navigate],
  );

  const logout = useCallback(async () => {
    await logoutSession();
    await Promise.all([refetchAuthConfig(), refetch()]);
  }, [refetch, refetchAuthConfig]);

  const value = useMemo<AuthContextValue>(
    () => ({
      currentUser,
      authMode,
      authMethod:
        authStatus === "authenticated" ? data?.auth_method : undefined,
      authStatus,
      error,
      isGlobalAdmin: currentUser?.global_role === "admin",
      loginAvailable: loginProviders.length > 0 || loginUrl !== null,
      loginProviders,
      login,
      loginWithProvider,
      logout,
      refreshCurrentUser,
    }),
    [
      authMode,
      authStatus,
      currentUser,
      data?.auth_method,
      error,
      loginUrl,
      loginProviders,
      login,
      loginWithProvider,
      logout,
      refreshCurrentUser,
    ],
  );

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
}
