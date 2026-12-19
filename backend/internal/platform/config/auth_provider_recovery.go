package config

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/google/uuid"
)

const authProviderFileLimit = 64 << 10

var errAuthProviderRecovery = errors.New("invalid authentication recovery configuration")

type AuthProviderRecovery struct {
	Provider       domain.AuthProviderSettings `json:"provider"`
	Administrator  string                      `json:"administrator_id"`
	Generation     string                      `json:"generation"`
	ClientSecret   string                      `json:"client_secret_file"`
	AllowedOrigins []string                    `json:"allowed_origins,omitempty"`
}

func LoadAuthProviderRecovery() (*AuthProviderRecovery, error) {
	path := os.Getenv("COYOTE_AUTH_PROVIDER_RECOVERY_FILE")
	if path == "" {
		return nil, nil
	}
	data, err := readAuthProviderFile(path)
	if err != nil {
		return nil, err
	}
	var result AuthProviderRecovery
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errAuthProviderRecovery
	}
	admin, adminErr := uuid.Parse(result.Administrator)
	if adminErr != nil || admin == uuid.Nil || admin.String() != result.Administrator || !domain.ValidOIDCRegistrationID(result.Provider.ID) ||
		result.Generation == "" || len(result.Generation) > 128 || strings.TrimSpace(result.Generation) != result.Generation || result.ClientSecret == "" {
		return nil, errAuthProviderRecovery
	}
	return &result, nil
}

func (recovery AuthProviderRecovery) Credential() ([]byte, error) {
	return readAuthProviderFile(recovery.ClientSecret)
}

func readAuthProviderFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > authProviderFileLimit {
		return nil, errAuthProviderRecovery
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errAuthProviderRecovery
	}
	defer func() { _ = file.Close() }()
	opened, statErr := file.Stat()
	if statErr != nil || !opened.Mode().IsRegular() {
		return nil, errAuthProviderRecovery
	}
	data, readErr := io.ReadAll(io.LimitReader(file, authProviderFileLimit+1))
	if readErr != nil || len(data) == 0 || len(data) > authProviderFileLimit {
		return nil, errAuthProviderRecovery
	}
	return data, nil
}
