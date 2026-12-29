import type { AuthProviderSettings } from "../types/authProvider";

export const googleIssuer = "https://accounts.google.com";
export const validID = /^[a-z0-9][a-z0-9_-]{0,62}$/;
export type ProviderType = "google" | "github" | "oidc";

export function providerType(provider?: AuthProviderSettings): ProviderType {
  if (provider?.kind === "github") return "github";
  return !provider || provider.issuer === googleIssuer ? "google" : "oidc";
}

export function readSettings(
  form: FormData,
  index: number,
  existing?: AuthProviderSettings,
): AuthProviderSettings {
  const get = (field: string) =>
    String(form.get(`${index}-${field}`) ?? "").trim();
  const type = existing ? providerType(existing) : get("type");
  const provider: AuthProviderSettings = {
    id: get("id"),
    label: get("label"),
    client_id: get("client"),
    kind: type === "github" ? "github" : "oidc",
  };
  if (
    !validID.test(provider.id) ||
    !provider.label ||
    new TextEncoder().encode(provider.label).length > 128 ||
    !provider.client_id
  )
    throw new Error(
      "Enter a valid registration ID, display label, and client ID.",
    );
  if (type === "github") return provider;
  const issuer = get("issuer");
  if (
    !URL.canParse(issuer) ||
    !issuer.startsWith("https://") ||
    /[?#]/.test(issuer) ||
    new URL(issuer).username ||
    new URL(issuer).password
  )
    throw new Error(
      "Enter a pinned HTTPS issuer URL without credentials, query, or fragment.",
    );
  provider.issuer = issuer;
  const scopes = get("scopes").split(/\s+/).filter(Boolean);
  if (scopes.length) {
    if (!scopes.includes("openid"))
      throw new Error("Custom scopes must include openid.");
    provider.scopes = scopes;
  }
  if (type === "google") {
    const hosted = get("hosted");
    const tenant = get("tenant");
    if (tenant && (!hosted || !/^C[a-zA-Z0-9]+$/.test(tenant)))
      throw new Error(
        "A Workspace customer ID requires a hosted domain and a stable C-prefixed customer ID.",
      );
    if (hosted) provider.google_hosted_domain = hosted;
    if (tenant) provider.directory_tenant_id = tenant;
  }
  return provider;
}
