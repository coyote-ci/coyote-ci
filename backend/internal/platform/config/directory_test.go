package config

import (
	"testing"
	"time"
)

func TestLoadDirectory(t *testing.T) {
	for _, name := range []string{"COYOTE_DIRECTORY_ENABLED", "COYOTE_DIRECTORY_GOOGLE_SERVICE_ACCOUNT",
		"COYOTE_DIRECTORY_GOOGLE_DELEGATED_ADMIN", "COYOTE_DIRECTORY_REFRESH_INTERVAL", "COYOTE_DIRECTORY_STALE_AFTER", "COYOTE_DIRECTORY_EXPIRE_AFTER"} {
		t.Setenv(name, "")
	}
	t.Setenv("COYOTE_DIRECTORY_REFRESH_INTERVAL", "ignored while disabled")
	settings, err := LoadDirectory()
	if err != nil || settings.Enabled || settings.Refresh != 5*time.Minute || settings.Stale != 15*time.Minute || settings.Expiry != 30*time.Minute {
		t.Fatalf("unexpected disabled defaults: %+v, %v", settings, err)
	}
	t.Setenv("COYOTE_DIRECTORY_ENABLED", "yes")
	if _, loadErr := LoadDirectory(); loadErr == nil {
		t.Fatal("accepted invalid enablement value")
	}
	t.Setenv("COYOTE_DIRECTORY_ENABLED", "true")
	if _, loadErr := LoadDirectory(); loadErr == nil {
		t.Fatal("accepted missing delegated credentials")
	}
	t.Setenv("COYOTE_DIRECTORY_GOOGLE_SERVICE_ACCOUNT", "directory@example.iam.gserviceaccount.com")
	t.Setenv("COYOTE_DIRECTORY_GOOGLE_DELEGATED_ADMIN", "reader@example.test")
	t.Setenv("COYOTE_DIRECTORY_REFRESH_INTERVAL", "6m")
	t.Setenv("COYOTE_DIRECTORY_STALE_AFTER", "14m")
	t.Setenv("COYOTE_DIRECTORY_EXPIRE_AFTER", "25m")
	settings, err = LoadDirectory()
	if err != nil || !settings.Enabled || settings.Refresh != 6*time.Minute || settings.Stale != 14*time.Minute || settings.Expiry != 25*time.Minute {
		t.Fatalf("unexpected configured settings: %+v, %v", settings, err)
	}
	for _, duration := range []string{"bad", "20s", "25h", "14m"} {
		t.Setenv("COYOTE_DIRECTORY_REFRESH_INTERVAL", duration)
		if _, loadErr := LoadDirectory(); loadErr == nil {
			t.Fatalf("accepted invalid refresh %s", duration)
		}
	}
}
