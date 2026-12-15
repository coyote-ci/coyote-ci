package config

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
)

type OIDCProvider struct {
	Kind               string  `json:"kind"`
	ID                 string  `json:"id"`
	Label              string  `json:"label"`
	Issuer             string  `json:"issuer"`
	ClientID           string  `json:"client_id"`
	ClientSecretEnv    string  `json:"client_secret_env"`
	ClientSecretFile   string  `json:"client_secret_file"`
	Scopes             *string `json:"scopes,omitempty"`
	CallbackURI        string  `json:"callback_uri"`
	GoogleHostedDomain string  `json:"google_hosted_domain"`
	DirectoryTenantID  string  `json:"directory_tenant_id"`
	Revision           string  `json:"revision"`
}

func LoadOIDCProviders() ([]OIDCProvider, error) {
	value := strings.TrimSpace(os.Getenv("OIDC_PROVIDERS"))
	if value == "" {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	var providers []OIDCProvider
	var trailing json.RawMessage
	if err := decoder.Decode(&providers); err != nil || len(providers) == 0 || decoder.Decode(&trailing) != io.EOF {
		return nil, errors.New("OIDC_PROVIDERS must be a nonempty JSON array of provider registrations")
	}
	return providers, nil
}

func (p OIDCProvider) SecretValue() (string, error) {
	env, file := strings.TrimSpace(p.ClientSecretEnv), strings.TrimSpace(p.ClientSecretFile)
	if (env == "") == (file == "") {
		return "", errors.New("exactly one OIDC client secret reference is required")
	}
	if env != "" {
		if strings.ContainsAny(env, "=\x00") {
			return "", errors.New("invalid OIDC client secret environment reference")
		}
		if secret := strings.TrimSpace(os.Getenv(env)); secret != "" {
			return secret, nil
		}
		return "", errors.New("OIDC client secret environment reference is empty")
	}
	secret, err := secretValue("", file, "client_secret_file")
	if err != nil {
		return "", errors.New("OIDC client secret file is missing, unreadable or empty")
	}
	return secret, nil
}
