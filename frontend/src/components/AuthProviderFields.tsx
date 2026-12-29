import { useState, type ReactNode } from "react";
import type { ManagedAuthProvider } from "../types/authProvider";
import {
  googleIssuer,
  providerType,
  validID,
  type ProviderType,
} from "./AuthProviderFields.helpers";

export function SettingsFields({
  index,
  existing,
  callbackOrigin,
  replaceRequired = false,
  setup = false,
  renderCallback,
  onIDChange,
}: {
  index: number;
  existing?: ManagedAuthProvider;
  callbackOrigin?: string;
  replaceRequired?: boolean;
  setup?: boolean;
  renderCallback?: (callback: string) => ReactNode;
  onIDChange?: (id: string) => void;
}) {
  const [type, setType] = useState(providerType(existing));
  const [id, setID] = useState(existing?.id ?? "");
  const [replace, setReplace] = useState(!existing || replaceRequired || setup);
  const field = (name: string) => `${index}-${name}`;
  const callbackID = setup ? id.trim() : id;
  const callback =
    existing?.callback_url ??
    (callbackOrigin && validID.test(callbackID)
      ? `${callbackOrigin}/auth/callback/${callbackID}`
      : undefined);
  return (
    <fieldset
      className={
        replaceRequired
          ? "job-form-fieldset provider-repair-fields"
          : "job-form-fieldset"
      }
    >
      <legend>
        {existing ? `Edit ${existing.id}` : "Provider registration"}
      </legend>
      <label>
        Provider type{" "}
        <select
          name={field("type")}
          value={type}
          disabled={Boolean(existing) && !setup}
          onChange={(event) => setType(event.target.value as ProviderType)}
        >
          <option value="google">Google</option>
          <option value="github">GitHub.com</option>
          <option value="oidc">Generic OIDC</option>
        </select>
      </label>
      <label>
        Registration ID{" "}
        <input
          name={field("id")}
          value={id}
          readOnly={Boolean(existing) && !setup}
          onChange={(event) => {
            setID(event.target.value);
            onIDChange?.(event.target.value);
          }}
        />
      </label>
      <label>
        Display label{" "}
        <input name={field("label")} defaultValue={existing?.label} />
      </label>
      <label>
        Client ID{" "}
        <input name={field("client")} defaultValue={existing?.client_id} />
      </label>
      {type !== "github" && (
        <>
          <label>
            Issuer{" "}
            <input
              key={type}
              name={field("issuer")}
              defaultValue={
                type === "google"
                  ? googleIssuer
                  : existing?.issuer === googleIssuer
                    ? ""
                    : existing?.issuer
              }
              readOnly={type === "google" || (Boolean(existing) && !setup)}
            />
          </label>
          <label>
            Scopes{" "}
            <input
              name={field("scopes")}
              defaultValue={existing?.scopes?.join(" ")}
              placeholder="openid email profile"
            />
          </label>
        </>
      )}
      {type === "google" && (
        <>
          <label>
            Workspace hosted domain{" "}
            <input
              name={field("hosted")}
              defaultValue={existing?.google_hosted_domain}
              readOnly={Boolean(existing) && !setup}
            />
          </label>
          <label>
            Workspace customer ID{" "}
            <input
              name={field("tenant")}
              defaultValue={existing?.directory_tenant_id}
              readOnly={Boolean(existing) && !setup}
            />
          </label>
        </>
      )}
      {existing && !replaceRequired && !setup && (
        <label>
          <input
            type="checkbox"
            checked={replace}
            onChange={(event) => setReplace(event.target.checked)}
          />{" "}
          Replace client secret
        </label>
      )}
      {replace && (
        <label>
          Client secret{" "}
          <input
            key={type}
            type="password"
            autoComplete="new-password"
            required={setup}
            name={field("secret")}
          />
        </label>
      )}
      {callback && (
        <p>
          Register this exact callback URL in your provider's OAuth client:{" "}
          {renderCallback ? renderCallback(callback) : <code>{callback}</code>}
        </p>
      )}
    </fieldset>
  );
}
