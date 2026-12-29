import { lazy, Suspense, useEffect, useState } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider } from "react-router-dom";
import { APIError, checkReadiness, getInstallationStatus } from "./api";
import type { InstallationStatus } from "./types/installationSetup";
import { AuthProvider } from "./auth";
import { loadInstallationSetup, router } from "./routes/router";
import { createOverviewAwareQueryCache } from "./utils/overviewSnapshots";

const InstallationSetupPage = lazy(loadInstallationSetup);

const queryClient = new QueryClient({
  queryCache: createOverviewAwareQueryCache(),
  defaultOptions: {
    queries: {
      retry: 1,
      staleTime: 2000,
    },
  },
});

export function App() {
  const [status, setStatus] = useState<InstallationStatus>();
  const [unavailable, setUnavailable] = useState(false);

  useEffect(() => {
    const controller = new AbortController();
    let retryTimer: number | undefined;

    async function probe() {
      try {
        const next = await getInstallationStatus(controller.signal).catch(
          async (error: unknown) => {
            if (!(error instanceof APIError) || error.status !== 404)
              throw error;
            await checkReadiness();
            return "ready" as const;
          },
        );
        if (controller.signal.aborted) return;
        if (
          next === "setup_required" &&
          window.location.pathname !== "/setup"
        ) {
          window.history.replaceState(null, "", "/setup");
        } else if (next === "ready" && window.location.pathname === "/setup") {
          window.location.replace("/");
          return;
        }
        setStatus(next);
        setUnavailable(false);
        if (next === "starting" && window.location.pathname !== "/setup") {
          retryTimer = window.setTimeout(probe, 1000);
        }
      } catch {
        if (!controller.signal.aborted) {
          setUnavailable(true);
          retryTimer = window.setTimeout(probe, 1000);
        }
      }
    }

    void probe();

    return () => {
      controller.abort();
      if (retryTimer !== undefined) {
        window.clearTimeout(retryTimer);
      }
    };
  }, []);

  if (
    status === "setup_required" ||
    (status === "starting" && window.location.pathname === "/setup")
  ) {
    return (
      <Suspense fallback={<p role="status">Loading installation setup...</p>}>
        <InstallationSetupPage initialStatus={status} />
      </Suspense>
    );
  }

  if (status !== "ready") {
    return (
      <div className="page-shell">
        <section className="panel">
          <h2>Starting Coyote CI</h2>
          <p className="subtle-text" role="status">
            {unavailable
              ? "The API is not responding yet. Retrying automatically."
              : "Waiting for the API and database schema to finish starting up."}
          </p>
        </section>
      </div>
    );
  }

  return (
    <QueryClientProvider client={queryClient}>
      <AuthProvider>
        <RouterProvider router={router} />
      </AuthProvider>
    </QueryClientProvider>
  );
}
