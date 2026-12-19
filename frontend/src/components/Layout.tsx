import { Suspense, useState } from "react";
import { Navigate, NavLink, Outlet, useLocation } from "react-router-dom";
import { AppShell, type AppShellNavigationSection } from "./AppShell";
import {
  canAdministerLocalRecovery,
  canManageAuthenticationProviders,
  canManageDirectoryGroups,
  canManageServiceAccounts,
  canReadSystemAudit,
  isLocalRecoverySession,
  useAuth,
} from "../auth-context";
import { useTheme } from "../theme-context";

const primaryNavigation: AppShellNavigationSection[] = [
  { to: "/dashboard", label: "Overview" },
  {
    to: "/projects",
    label: "Projects",
    children: [
      { to: "/projects", label: "Project directory" },
      { to: "/jobs", label: "All jobs" },
    ],
  },
  {
    to: "/builds",
    label: "Activity",
    children: [
      { to: "/builds", label: "Builds" },
      { to: "/queue", label: "Queue" },
      { to: "/workers", label: "Workers" },
    ],
  },
  { to: "/artifacts", label: "Artifacts" },
];

const publicNavigation: AppShellNavigationSection[] = [
  { to: "/projects", label: "Projects" },
];

const sessionRoute = "/settings/profile";
const recoveryAdminNavigation = [
  { to: "/settings/users", label: "Users" },
  {
    to: "/settings/authentication-providers",
    label: "Authentication Providers",
  },
];

function isPublicRoute(pathname: string): boolean {
  return (
    pathname === "/projects" ||
    /^\/projects\/[^/]+(?:\/builds\/[^/]+)?$/.test(pathname)
  );
}

export function Layout() {
  const location = useLocation();
  const { theme, toggleTheme } = useTheme();
  const auth = useAuth();
  const {
    currentUser,
    authMode,
    authStatus,
    error,
    isGlobalAdmin,
    loginAvailable,
    loginProviders = [],
    login,
    logout,
    refreshCurrentUser,
  } = auth;
  const isAnonymous = authStatus === "unauthenticated";
  const recovery = isLocalRecoverySession(auth);
  const recoveryNavigation = [
    { to: sessionRoute, label: "Session" },
    ...(canAdministerLocalRecovery(auth) ? recoveryAdminNavigation : []),
  ];
  const recoveryRouteAllowed = recoveryNavigation.some(
    ({ to }) => to === location.pathname,
  );
  const [choosingProvider, setChoosingProvider] = useState(false);
  const [loginFailed, setLoginFailed] = useState(false);
  const showProviderSelection =
    isAnonymous && choosingProvider && loginProviders.length > 1;

  function startLogin(providerID?: string) {
    setLoginFailed(false);
    try {
      if (providerID === undefined) login();
      else auth.loginWithProvider?.(providerID);
    } catch {
      setLoginFailed(true);
    }
  }
  const showNavigation = authStatus === "authenticated";
  const showUsersLink = authMode === "disabled" || isGlobalAdmin;
  const showTokensLink = authMode !== "disabled";
  const displayName = currentUser?.display_name || currentUser?.email;
  const settingsNavigation = [
    { to: "/settings/profile", label: "Profile" },
    { to: "/settings/my-notifications", label: "My notifications" },
    { to: "/settings/credentials", label: "Credentials" },
    {
      to: "/settings/source-control",
      label: "Source Control",
      visible: isGlobalAdmin,
    },
    {
      to: "/settings/notifications",
      label: "Notifications",
      visible: showUsersLink,
    },
    {
      to: "/settings/my-api-tokens",
      label: "My API Tokens",
      visible: showTokensLink,
    },
    { to: "/settings/users", label: "Users", visible: showUsersLink },
    {
      to: "/settings/service-accounts",
      label: "Service Accounts",
      visible: canManageServiceAccounts(auth),
    },
    {
      to: "/settings/audit-log",
      label: "Audit Log",
      visible: canReadSystemAudit(auth),
    },
    {
      to: "/settings/directory-groups",
      label: "Directory Groups",
      visible: canManageDirectoryGroups(auth),
    },
    {
      to: "/settings/authentication-providers",
      label: "Authentication Providers",
      visible: canManageAuthenticationProviders(auth),
    },
  ];

  return (
    <div className="app">
      <header className="header">
        <div className="header-row">
          <NavLink
            to={recovery ? sessionRoute : "/"}
            className="logo"
            aria-label="Coyote CI home"
          >
            <img src="/coyote-wordmark.svg" width="109" height="28" alt="" />
          </NavLink>
          <div className="header-actions">
            {authStatus === "authenticated" && displayName && (
              <div className="identity-chip">
                <span>{displayName}</span>
                {(authMode === "oidc" || recovery) && (
                  <button
                    type="button"
                    className="header-secondary-button"
                    onClick={() => void logout()}
                  >
                    Logout
                  </button>
                )}
              </div>
            )}
            {isAnonymous && loginAvailable && (
              <button
                type="button"
                className="header-secondary-button"
                aria-expanded={
                  loginProviders.length > 1 ? showProviderSelection : undefined
                }
                onClick={() => {
                  if (loginProviders.length > 1)
                    setChoosingProvider(!choosingProvider);
                  else startLogin();
                }}
              >
                <img src="/coyote-emblem.svg" width="24" height="24" alt="" />
                Sign in
              </button>
            )}
            <button
              type="button"
              className="theme-toggle"
              onClick={toggleTheme}
              aria-label={`Switch to ${theme === "dark" ? "light" : "dark"} theme`}
              title={`Switch to ${theme === "dark" ? "light" : "dark"} theme`}
            >
              <span className="theme-toggle-label">Theme</span>
              <span className="theme-toggle-value">{theme}</span>
            </button>
          </div>
        </div>
      </header>
      <main className="main">
        {showProviderSelection && (
          <div className="auth-panel-shell">
            <section
              className="panel auth-state-panel"
              aria-labelledby="provider-heading"
            >
              <h2 id="provider-heading">Choose a sign-in provider</h2>
              <div className="job-form-actions">
                {loginProviders.map(({ id, label }) => (
                  <button type="button" key={id} onClick={() => startLogin(id)}>
                    {label}
                  </button>
                ))}
              </div>
            </section>
          </div>
        )}
        {isAnonymous && loginFailed && (
          <p role="alert">Unable to start sign-in. Please try again.</p>
        )}
        {isAnonymous && authMode === "oidc" && !loginAvailable && (
          <div className="auth-panel-shell">
            <AuthStatePanel
              title="Sign-in unavailable"
              message="No sign-in provider is available."
              actionLabel="Retry"
              onAction={() => void refreshCurrentUser()}
            />
          </div>
        )}
        {authStatus === "loading" && (
          <div className="auth-panel-shell">
            <AuthStatePanel
              title="Loading session"
              message="Checking your Coyote CI session."
            />
          </div>
        )}
        {authStatus === "error" && (
          <div className="auth-panel-shell">
            <AuthStatePanel
              title="Unable to load session"
              message={
                error?.message ?? "The current session could not be loaded."
              }
              actionLabel="Retry"
              onAction={() => void refreshCurrentUser()}
            />
          </div>
        )}
        {isAnonymous && !isPublicRoute(location.pathname) && (
          <Navigate to="/projects" replace />
        )}
        {recovery && !recoveryRouteAllowed && (
          <Navigate to={sessionRoute} replace />
        )}
        {((authStatus === "authenticated" &&
          (!recovery || recoveryRouteAllowed)) ||
          (isAnonymous && isPublicRoute(location.pathname))) && (
          <AppShell
            primaryNavigation={
              recovery
                ? recoveryNavigation
                : showNavigation
                  ? [
                      ...primaryNavigation,
                      {
                        to: "/settings/profile",
                        label: "Settings",
                        children: settingsNavigation,
                      },
                    ]
                  : publicNavigation
            }
          >
            <Suspense fallback={<RouteLoadingPanel />}>
              <Outlet />
            </Suspense>
          </AppShell>
        )}
      </main>
    </div>
  );
}

function RouteLoadingPanel() {
  return (
    <section className="panel auth-state-panel">
      <h2>Loading page</h2>
      <p className="subtle-text">Opening the requested Coyote CI view.</p>
    </section>
  );
}

function AuthStatePanel({
  title,
  message,
  actionLabel,
  onAction,
}: {
  title: string;
  message: string;
  actionLabel?: string;
  onAction?: () => void;
}) {
  return (
    <section className="panel auth-state-panel">
      <h2>{title}</h2>
      <p className="subtle-text">{message}</p>
      {actionLabel && onAction && (
        <button type="button" onClick={onAction}>
          {actionLabel}
        </button>
      )}
    </section>
  );
}
