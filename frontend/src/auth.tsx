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
    error: authConfigError,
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
        error:
          authConfigError instanceof Error
            ? authConfigError
            : new Error(String(authConfigError)),
        loginUrl: null,
      };
    }

    const nextAuthMode = authConfig?.auth_mode ?? null;
    const nextLoginURL = authConfig?.login_url ?? null;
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
    authConfigError,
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

  const login = useCallback(() => {
    if (loginUrl) {
      navigate(loginUrl);
    }
  }, [loginUrl, navigate]);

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
      loginAvailable: loginUrl !== null,
      login,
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
      login,
      logout,
      refreshCurrentUser,
    ],
  );

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
}
