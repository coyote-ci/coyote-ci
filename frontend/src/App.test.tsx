import { render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { APIError, checkReadiness, getInstallationStatus } from "./api";
import { App } from "./App";

vi.mock("./routes/router", () => ({
  router: {},
  loadInstallationSetup: async () => ({
    default: ({ initialStatus }: { initialStatus: string }) => (
      <p>Installer: {initialStatus}</p>
    ),
  }),
}));
vi.mock("react-router-dom", () => ({
  RouterProvider: () => <p>Ordinary routes</p>,
}));
vi.mock("./auth", () => ({
  AuthProvider: ({ children }: { children: React.ReactNode }) => children,
}));
vi.mock("./api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./api")>()),
  checkReadiness: vi.fn(),
  getInstallationStatus: vi.fn(),
}));

afterEach(() => {
  window.history.replaceState(null, "", "/");
  vi.resetAllMocks();
});

it.each(["setup_required", "starting"] as const)(
  "keeps %s outside the ordinary router",
  async (status) => {
    window.history.replaceState(
      null,
      "",
      status === "starting" ? "/setup" : "/projects/retained",
    );
    vi.mocked(getInstallationStatus).mockResolvedValue(status);
    render(<App />);
    expect(await screen.findByText(`Installer: ${status}`)).toBeInTheDocument();
    expect(window.location.pathname).toBe("/setup");
    expect(screen.queryByText("Ordinary routes")).not.toBeInTheDocument();
    expect(checkReadiness).not.toHaveBeenCalled();
  },
);

it("preserves a ready deep link", async () => {
  window.history.replaceState(
    null,
    "",
    "/projects/retained?view=builds#history",
  );
  vi.mocked(getInstallationStatus).mockResolvedValue("ready");
  render(<App />);
  expect(await screen.findByText("Ordinary routes")).toBeInTheDocument();
  expect(window.location.href).toContain(
    "/projects/retained?view=builds#history",
  );
});

it("keeps an existing deep link while a commissioned installation restarts", async () => {
  window.history.replaceState(
    null,
    "",
    "/projects/retained?view=builds#history",
  );
  vi.mocked(getInstallationStatus)
    .mockResolvedValueOnce("starting")
    .mockResolvedValue("ready");
  render(<App />);
  expect(screen.getByText("Starting Coyote CI")).toBeInTheDocument();
  expect(
    await screen.findByText("Ordinary routes", {}, { timeout: 3000 }),
  ).toBeInTheDocument();
  expect(window.location.href).toContain(
    "/projects/retained?view=builds#history",
  );
  expect(screen.queryByText(/Installer:/)).not.toBeInTheDocument();
});

it("retries unavailable status and uses legacy readiness only for 404", async () => {
  vi.mocked(getInstallationStatus)
    .mockRejectedValueOnce(new APIError(503, "unavailable"))
    .mockRejectedValueOnce(new APIError(404, "not found"));
  render(<App />);
  expect(await screen.findByText(/Retrying automatically/)).toBeInTheDocument();
  expect(checkReadiness).not.toHaveBeenCalled();
  expect(
    await screen.findByText("Ordinary routes", {}, { timeout: 3000 }),
  ).toBeInTheDocument();
  expect(checkReadiness).toHaveBeenCalledTimes(1);
});
