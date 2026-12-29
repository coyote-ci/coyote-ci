import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import * as setup from "../api";
import type { SetupProgress } from "../types/installationSetup";
import InstallationSetupPage from "./InstallationSetupPage";

vi.mock("../api", async (importOriginal) => ({
  ...(await importOriginal<typeof setup>()),
  getSetupSession: vi.fn(),
  getSetupProgress: vi.fn(),
  redeemSetupCode: vi.fn(),
  validateSetupStorage: vi.fn(),
  saveSetupProvider: vi.fn(),
  authorizeSetupProvider: vi.fn(),
  completeSetup: vi.fn(),
  getInstallationStatus: vi.fn(),
}));

const provider = {
  id: "github",
  label: "GitHub",
  kind: "github" as const,
  client_id: "public-client",
};
const initial = { revision: 0, storage_validated: false };
const saved = { revision: 1, storage_validated: true, provider };
const proved = { ...saved, proof_expires_at: "2099-01-01T00:00:00Z" };
const denied = (status: number) =>
  new setup.APIError(status, "do not render this response");

function show(progress: SetupProgress = initial) {
  vi.mocked(setup.getSetupProgress).mockResolvedValue(progress);
  render(<InstallationSetupPage initialStatus="setup_required" />);
  return {
    click: fireEvent.click,
    type: (element: HTMLElement, value: string) =>
      fireEvent.change(element, { target: { value } }),
    selectOptions: (element: HTMLElement, value: string) =>
      fireEvent.change(element, { target: { value } }),
  };
}

beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(setup.getInstallationStatus).mockResolvedValue("setup_required");
  vi.mocked(setup.getSetupSession).mockResolvedValue({
    expires_at: new Date(Date.now() + 3600000).toISOString(),
  });
});

afterEach(() => vi.unstubAllGlobals());

it("copies the issuance command and announces the result", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal(
    "navigator",
    Object.create(navigator, { clipboard: { value: { writeText } } }),
  );
  vi.mocked(setup.getSetupSession).mockRejectedValueOnce(denied(401));
  show();
  fireEvent.click(
    await screen.findByRole("button", { name: "Copy setup command" }),
  );
  expect(writeText).toHaveBeenCalledWith(
    "server installation issue-setup-code --epoch N",
  );
  expect(await screen.findByText("Setup command copied.")).toHaveAttribute(
    "role",
    "status",
  );
});

it("marks completed steps and leaves the callback selectable on copy failure", async () => {
  const writeText = vi.fn().mockRejectedValue(new Error("Clipboard denied"));
  vi.stubGlobal(
    "navigator",
    Object.create(navigator, { clipboard: { value: { writeText } } }),
  );
  show(saved);
  const copy = await screen.findByRole("button", {
    name: /^copy callback url$/i,
  });
  expect(screen.getByText("Welcome")).toHaveTextContent(
    "\u2713 Welcome (completed)",
  );
  expect(screen.getByText("Identity provider")).toHaveAttribute(
    "aria-current",
    "step",
  );
  fireEvent.click(copy);
  const callback = `${window.location.origin}/auth/callback/github`;
  expect(writeText).toHaveBeenCalledWith(callback);
  expect(
    await screen.findByText(/Select and copy the text manually/),
  ).toHaveAttribute("role", "status");
  expect(screen.getByText(callback)).toBeVisible();
});

it.each(["starting", "ready"] as const)(
  "recognizes another tab's %s status without submitting completion",
  async (status) => {
    show(saved);
    await screen.findByRole("heading", {
      name: "Connect an identity provider",
    });
    vi.mocked(setup.getInstallationStatus).mockResolvedValue(status);
    fireEvent.focus(window);
    if (status === "starting") {
      expect(
        await screen.findByText(/Waiting for the application to become ready/),
      ).toHaveAttribute("role", "status");
      vi.mocked(setup.getInstallationStatus).mockResolvedValue("ready");
    }
    expect(
      await screen.findByRole(
        "link",
        { name: "Continue to sign in" },
        { timeout: 3000 },
      ),
    ).toHaveAttribute("href", "/");
    expect(setup.completeSetup).not.toHaveBeenCalled();
  },
);

it("polls for completion while the wizard remains visible", async () => {
  vi.useFakeTimers();
  try {
    vi.mocked(setup.getInstallationStatus)
      .mockRejectedValueOnce(denied(503))
      .mockResolvedValue("ready");
    show(saved);
    await act(() => vi.advanceTimersByTimeAsync(5000));
    expect(
      screen.getByRole("heading", { name: "Connect an identity provider" }),
    ).toBeVisible();
    await act(() => vi.advanceTimersByTimeAsync(5000));
    expect(
      screen.getByRole("link", { name: "Continue to sign in" }),
    ).toBeVisible();
    expect(setup.completeSetup).not.toHaveBeenCalled();
  } finally {
    vi.useRealTimers();
  }
});

it("redeems a code, validates storage, saves a provider and finishes through the relay", async () => {
  vi.mocked(setup.getSetupSession).mockRejectedValueOnce(denied(401));
  const user = show();
  await user.type(await screen.findByLabelText("Setup code"), "first-code");
  await user.click(screen.getByRole("button", { name: "Redeem code" }));
  expect(setup.redeemSetupCode).toHaveBeenCalledWith("first-code");
  const validate = await screen.findByRole("button", {
    name: "Validate storage",
  });
  vi.mocked(setup.validateSetupStorage).mockRejectedValueOnce(denied(400));
  await user.click(validate);
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Check server logs",
  );
  vi.mocked(setup.getSetupProgress).mockResolvedValue({
    ...initial,
    storage_validated: true,
  });
  await user.click(validate);
  await user.selectOptions(
    await screen.findByLabelText("Provider type"),
    "github",
  );
  await user.type(screen.getByLabelText("Registration ID"), provider.id);
  await user.type(screen.getByLabelText("Display label"), provider.label);
  await user.type(screen.getByLabelText("Client ID"), provider.client_id);
  await user.type(screen.getByLabelText("Client secret"), "provider-secret");
  vi.mocked(setup.getSetupProgress).mockResolvedValue(saved);
  await user.click(screen.getByRole("button", { name: "Save provider" }));
  expect(setup.saveSetupProvider).toHaveBeenCalledWith(
    0,
    provider,
    "provider-secret",
  );
  vi.mocked(setup.authorizeSetupProvider).mockResolvedValue({
    authorization_url: "https://id.example/authorize",
  });
  await user.click(
    await screen.findByRole("button", { name: "Start verification" }),
  );
  expect(
    await screen.findByRole("link", { name: "Open provider in a new tab" }),
  ).toHaveAttribute("target", "_blank");
  await user.click(screen.getByRole("button", { name: "Check verification" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "If verification did not finish",
  );
  await user.click(screen.getByRole("button", { name: "Dismiss attempt" }));
  expect(
    screen.queryByRole("link", { name: "Open provider in a new tab" }),
  ).not.toBeInTheDocument();
  vi.mocked(setup.getSetupProgress).mockResolvedValue(proved);
  fireEvent.focus(window);
  expect(await screen.findByText(/profile metadata/)).toBeInTheDocument();
  await user.type(screen.getByLabelText("Email"), "admin@example.test");
  await user.type(screen.getByLabelText("Display name (optional)"), "Admin");
  await user.click(screen.getByRole("button", { name: "Review installation" }));
  expect(screen.getByText("admin@example.test")).toBeInTheDocument();
  vi.mocked(setup.completeSetup).mockRejectedValue(
    new TypeError("connection lost"),
  );
  vi.mocked(setup.getInstallationStatus)
    .mockResolvedValueOnce("starting")
    .mockResolvedValue("ready");
  await user.click(
    screen.getByRole("button", { name: "Complete installation" }),
  );
  expect(
    await screen.findByText(
      "Configuration is saved. The application is starting.",
    ),
  ).toBeInTheDocument();
  expect(
    await screen.findByRole(
      "link",
      { name: "Continue to sign in" },
      { timeout: 3000 },
    ),
  ).toHaveAttribute("href", "/");
  expect(setup.completeSetup).toHaveBeenCalledExactlyOnceWith(1, {
    email: "admin@example.test",
    display_name: "Admin",
  });
});

it("restores a saved provider after an expired session and handles concurrent revisions", async () => {
  const user = show({ ...saved, proof_expires_at: "2000-01-01T00:00:00Z" });
  expect(await screen.findByText(/Verification expired/)).toBeInTheDocument();
  vi.mocked(setup.authorizeSetupProvider).mockRejectedValueOnce(denied(409));
  vi.mocked(setup.getSetupProgress).mockResolvedValue({
    ...saved,
    revision: 2,
  });
  await user.click(screen.getByRole("button", { name: "Start verification" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "prerequisites changed",
  );
  vi.mocked(setup.authorizeSetupProvider).mockRejectedValueOnce(denied(401));
  await user.click(screen.getByRole("button", { name: "Start verification" }));
  expect(setup.authorizeSetupProvider).toHaveBeenLastCalledWith(2);
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "expired or was replaced",
  );
  await user.type(screen.getByLabelText("Setup code"), "replacement");
  await user.click(screen.getByRole("button", { name: "Redeem code" }));
  expect(
    await screen.findByText(/Verify the administrator account/),
  ).toBeInTheDocument();
  expect(screen.queryByLabelText("Client secret")).not.toBeInTheDocument();
});

it("re-verifies the saved provider after a completion conflict leaves its proof unchanged", async () => {
  const user = show(proved);
  await user.type(await screen.findByLabelText("Email"), "admin@example.test");
  await user.click(screen.getByRole("button", { name: "Review installation" }));
  vi.mocked(setup.completeSetup).mockRejectedValueOnce(denied(409));
  await user.click(
    screen.getByRole("button", { name: "Complete installation" }),
  );
  expect(
    await screen.findByText(/Verify the saved provider again/),
  ).toBeVisible();
  expect(screen.queryByLabelText("Client secret")).not.toBeInTheDocument();
  vi.mocked(setup.authorizeSetupProvider).mockResolvedValue({
    authorization_url: "https://id.example/authorize",
  });
  await user.click(screen.getByRole("button", { name: "Start verification" }));
  expect(setup.authorizeSetupProvider).toHaveBeenCalledWith(proved.revision);
  await user.click(
    await screen.findByRole("button", { name: "Check verification" }),
  );
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "If verification did not finish",
  );
  expect(screen.queryByLabelText("Email")).not.toBeInTheDocument();
  vi.mocked(setup.getSetupProgress).mockResolvedValue({
    ...proved,
    proof_expires_at: "2099-01-01T00:01:00Z",
  });
  await user.click(screen.getByRole("button", { name: "Check verification" }));
  expect(await screen.findByLabelText("Email")).toHaveValue(
    "admin@example.test",
  );
  await user.click(screen.getByRole("button", { name: "Review installation" }));
  vi.mocked(setup.getInstallationStatus).mockResolvedValue("ready");
  await user.click(
    screen.getByRole("button", { name: "Complete installation" }),
  );
  expect(
    await screen.findByRole("link", { name: "Continue to sign in" }),
  ).toBeVisible();
  expect(setup.saveSetupProvider).not.toHaveBeenCalled();
  expect(setup.completeSetup).toHaveBeenCalledTimes(2);
});

it("recovers an unconfirmed completion without replaying it", async () => {
  const user = show(proved);
  await user.type(await screen.findByLabelText("Email"), "admin@example.test");
  await user.click(screen.getByRole("button", { name: "Review installation" }));
  vi.mocked(setup.completeSetup).mockRejectedValue(denied(503));
  vi.mocked(setup.getInstallationStatus).mockResolvedValue("setup_required");
  await user.click(
    screen.getByRole("button", { name: "Complete installation" }),
  );
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Completion was not confirmed",
  );
  expect(screen.getByLabelText("Email")).toHaveValue("admin@example.test");
  expect(setup.completeSetup).toHaveBeenCalledTimes(1);
});

it("retries loading a session and handles rate limiting without echoing errors", async () => {
  vi.mocked(setup.getSetupSession)
    .mockRejectedValueOnce(denied(403))
    .mockRejectedValue(denied(401));
  const user = show();
  expect(await screen.findByRole("alert")).toHaveTextContent("canonical HTTPS");
  await user.click(screen.getByRole("button", { name: "Try again" }));
  await user.type(await screen.findByLabelText("Setup code"), "rate-limited");
  vi.mocked(setup.redeemSetupCode).mockRejectedValue(
    new setup.SetupCodeError(429, 10),
  );
  await user.click(screen.getByRole("button", { name: "Redeem code" }));
  await waitFor(() =>
    expect(screen.getByRole("button", { name: "Redeem code" })).toBeDisabled(),
  );
  expect(screen.getByLabelText("Setup code")).toHaveValue("");
});
