package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOIDCProviders(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
	}{
		{"malformed", `[{`},
		{"empty array", `[]`},
		{"null", `null`},
		{"unknown field", `[{"client_secret":"do-not-disclose"}]`},
		{"trailing value", `[{"id":"custom"}] []`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("OIDC_PROVIDERS", test.value)
			providers, err := LoadOIDCProviders()
			if err == nil || providers != nil || strings.Contains(err.Error(), "do-not-disclose") {
				t.Fatal("expected a sanitized registry configuration error")
			}
		})
	}
	t.Setenv("OIDC_PROVIDERS", " ")
	if providers, loadErr := LoadOIDCProviders(); loadErr != nil || providers != nil {
		t.Fatal("empty registry must select the legacy configuration")
	}
	t.Setenv("OIDC_PROVIDERS", `[{"id":"custom","kind":"oidc","client_secret_env":"OIDC_TEST_SECRET"},{"id":"github","kind":"github","client_secret_file":"/run/secrets/github"}]`)
	providers, err := LoadOIDCProviders()
	if err != nil || len(providers) != 2 || providers[0].ID != "custom" || providers[0].Kind != "oidc" || providers[0].ClientSecretEnv != "OIDC_TEST_SECRET" ||
		providers[1].ID != "github" || providers[1].Kind != "github" || providers[1].ClientSecretFile != "/run/secrets/github" || providers[1].Scopes != nil {
		t.Fatal("expected registry order and secret references to be preserved")
	}
}

func TestOIDCProviderSecretValue(t *testing.T) {
	t.Setenv("OIDC_TEST_SECRET", " env-value\n")
	t.Setenv("OIDC_TEST_EMPTY_SECRET", " ")
	secretFile := filepath.Join(t.TempDir(), "private-reference")
	if writeErr := os.WriteFile(secretFile, []byte("file-value\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	for _, test := range []struct {
		name     string
		provider OIDCProvider
		want     string
	}{
		{"env", OIDCProvider{ClientSecretEnv: "OIDC_TEST_SECRET"}, "env-value"},
		{"file", OIDCProvider{ClientSecretFile: secretFile}, "file-value"},
		{"neither", OIDCProvider{}, ""},
		{"both", OIDCProvider{ClientSecretEnv: "OIDC_TEST_SECRET", ClientSecretFile: secretFile}, ""},
		{"invalid env", OIDCProvider{ClientSecretEnv: "OIDC_TEST_SECRET=private-reference"}, ""},
		{"empty env", OIDCProvider{ClientSecretEnv: "OIDC_TEST_EMPTY_SECRET"}, ""},
		{"missing file", OIDCProvider{ClientSecretFile: secretFile + ".missing"}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			secret, err := test.provider.SecretValue()
			if test.want == "" {
				if secret != "" || err == nil || strings.Contains(err.Error(), "private-reference") {
					t.Fatal("expected a sanitized secret reference error")
				}
			} else if err != nil || secret != test.want {
				t.Fatal("could not resolve the configured OIDC secret")
			}
		})
	}
}
