package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

func TestAuthProviderRecoveryFile(t *testing.T) {
	const flag = "COYOTE_AUTH_PROVIDER_RECOVERY_FILE"
	t.Setenv(flag, "")
	if recovery, err := LoadAuthProviderRecovery(); recovery != nil || err != nil {
		t.Fatalf("unset path should preserve legacy startup: %v", err)
	}
	directory := t.TempDir()
	path := filepath.Join(directory, "recovery.json")
	secretPath := filepath.Join(directory, "mounted-secret")
	secretTarget := filepath.Join(directory, "secret-data")
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(secretTarget, []byte("fixture-credential"))
	if err := os.Symlink(secretTarget, secretPath); err != nil {
		t.Fatal(err)
	}
	baseline := AuthProviderRecovery{Provider: domain.AuthProviderSettings{ID: "google", Kind: "oidc", Issuer: "https://accounts.google.com", ClientID: "client"},
		Administrator: "00000000-0000-4000-8000-000000000074", Generation: "mount-1", ClientSecret: secretPath}
	encode := func(value AuthProviderRecovery) []byte {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	t.Setenv(flag, path)
	data := encode(baseline)
	write(path, data)
	loaded, err := LoadAuthProviderRecovery()
	if err != nil || loaded.Generation != baseline.Generation || loaded.Provider.ID != "google" {
		t.Fatalf("valid recovery configuration was rejected: %v", err)
	}
	if credential, loadErr := loaded.Credential(); loadErr != nil || string(credential) != "fixture-credential" {
		t.Fatal("could not read the mounted credential symlink")
	}
	for name, edited := range map[string][]byte{
		"trailing object": append(append([]byte(nil), data...), []byte(` {}`)...),
		"unknown field":   append([]byte(`{"unexpected":"fixture-credential",`), data[1:]...),
		"oversized":       []byte(strings.Repeat("x", authProviderFileLimit+1)),
		"empty":           nil,
	} {
		t.Run(name, func(t *testing.T) {
			write(path, edited)
			if result, loadErr := LoadAuthProviderRecovery(); result != nil || loadErr != errAuthProviderRecovery {
				t.Fatal("invalid recovery file was not rejected with a sanitized error")
			}
		})
	}
	for _, edit := range []func(*AuthProviderRecovery){
		func(value *AuthProviderRecovery) { value.Administrator = "unbound" },
		func(value *AuthProviderRecovery) { value.Generation = "" },
		func(value *AuthProviderRecovery) { value.Generation = " bad " },
		func(value *AuthProviderRecovery) { value.Provider.ID = "Invalid Registration" },
		func(value *AuthProviderRecovery) { value.ClientSecret = "" },
	} {
		candidate := baseline
		edit(&candidate)
		write(path, encode(candidate))
		if _, loadErr := LoadAuthProviderRecovery(); !errors.Is(loadErr, errAuthProviderRecovery) {
			t.Fatal("invalid recovery settings were accepted")
		}
	}
	for _, invalidSecret := range []string{directory, filepath.Join(directory, "missing")} {
		baseline.ClientSecret = invalidSecret
		if _, loadErr := baseline.Credential(); loadErr != errAuthProviderRecovery {
			t.Fatal("invalid credential path was not rejected with a sanitized error")
		}
	}
}
