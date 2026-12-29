import type { AuthProviderSettings } from "./authProvider";

export type InstallationStatus = "setup_required" | "starting" | "ready";

export interface SetupProgress {
  revision: number;
  storage_validated: boolean;
  provider?: AuthProviderSettings;
  proof_expires_at?: string;
}

export interface SetupProfile {
  email: string;
  display_name?: string;
}
