package config

import (
	"errors"
	"os"
	"strconv"

	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
)

var ErrApplicationConfigurationPolicy = errors.New("invalid application configuration deployment policy")

type ApplicationConfigurationPolicy struct {
	mode  string
	epoch int64
}

func LoadApplicationConfigurationPolicy() (ApplicationConfigurationPolicy, error) {
	return ParseApplicationConfigurationPolicy(os.Getenv("COYOTE_APPLICATION_CONFIG_MODE"), os.Getenv("COYOTE_APPLICATION_CONFIG_EPOCH"))
}

func ParseApplicationConfigurationPolicy(mode, epochText string) (ApplicationConfigurationPolicy, error) {
	switch mode {
	case "", "deployment", "application", "recovery":
	default:
		return ApplicationConfigurationPolicy{}, ErrApplicationConfigurationPolicy
	}
	var epoch int64
	if epochText != "" || mode == "application" || mode == "recovery" {
		parsed, err := strconv.ParseInt(epochText, 10, 64)
		if err != nil || parsed <= 0 || strconv.FormatInt(parsed, 10) != epochText {
			return ApplicationConfigurationPolicy{}, ErrApplicationConfigurationPolicy
		}
		epoch = parsed
	}
	return ApplicationConfigurationPolicy{mode: mode, epoch: epoch}, nil
}

func (policy ApplicationConfigurationPolicy) AllowsApplication() bool {
	return policy.mode == "application"
}

func (policy ApplicationConfigurationPolicy) AllowsLocalRecovery() bool {
	return !policy.AllowsApplication()
}

func (policy ApplicationConfigurationPolicy) Epoch() int64 {
	return policy.epoch
}

func LoadApplicationConfigurationKeyring() (*secret.CredentialCipher, error) {
	return loadApplicationConfigurationKeyring(os.Getenv("COYOTE_APPLICATION_CONFIG_KEYRING_FILE"))
}

func loadApplicationConfigurationKeyring(path string) (*secret.CredentialCipher, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, secret.ErrInvalidKeyring
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, secret.ErrInvalidKeyring
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		return nil, secret.ErrInvalidKeyring
	}
	return secret.ParseKeyring(file)
}
