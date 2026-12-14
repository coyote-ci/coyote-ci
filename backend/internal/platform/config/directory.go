package config

import (
	"errors"
	"fmt"
	"net/mail"
	"strconv"
	"time"
)

type DirectoryConfig struct {
	Enabled                bool
	RegistrationID         string
	ServiceAccount         string
	DelegatedAdmin         string
	Refresh, Stale, Expiry time.Duration
}

func LoadDirectory() (DirectoryConfig, error) {
	enabled, err := strconv.ParseBool(getEnv("COYOTE_DIRECTORY_ENABLED", "false"))
	if err != nil {
		return DirectoryConfig{}, errors.New("COYOTE_DIRECTORY_ENABLED must be a boolean")
	}
	settings := DirectoryConfig{Enabled: enabled, Refresh: 5 * time.Minute, Stale: 15 * time.Minute, Expiry: 30 * time.Minute}
	if !enabled {
		return settings, nil
	}
	settings.RegistrationID = getEnv("COYOTE_DIRECTORY_REGISTRATION_ID", "")
	settings.ServiceAccount = getEnv("COYOTE_DIRECTORY_GOOGLE_SERVICE_ACCOUNT", "")
	settings.DelegatedAdmin = getEnv("COYOTE_DIRECTORY_GOOGLE_DELEGATED_ADMIN", "")
	for _, field := range []struct{ name, value string }{
		{"COYOTE_DIRECTORY_GOOGLE_SERVICE_ACCOUNT", settings.ServiceAccount},
		{"COYOTE_DIRECTORY_GOOGLE_DELEGATED_ADMIN", settings.DelegatedAdmin},
	} {
		address, parseErr := mail.ParseAddress(field.value)
		if parseErr != nil || address.Address != field.value {
			return DirectoryConfig{}, fmt.Errorf("%s must be a plain email address", field.name)
		}
	}
	for _, field := range []struct {
		name  string
		value *time.Duration
	}{
		{"COYOTE_DIRECTORY_REFRESH_INTERVAL", &settings.Refresh},
		{"COYOTE_DIRECTORY_STALE_AFTER", &settings.Stale},
		{"COYOTE_DIRECTORY_EXPIRE_AFTER", &settings.Expiry},
	} {
		duration, parseErr := time.ParseDuration(getEnv(field.name, field.value.String()))
		if parseErr != nil || duration < 30*time.Second || duration > 24*time.Hour {
			return DirectoryConfig{}, fmt.Errorf("%s must be a duration from 30s to 24h", field.name)
		}
		*field.value = duration
	}
	if settings.Refresh >= settings.Stale || settings.Stale >= settings.Expiry {
		return DirectoryConfig{}, errors.New("directory freshness must satisfy refresh interval < stale warning < hard expiry")
	}
	return settings, nil
}
