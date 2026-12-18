package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/platform/secret"
)

func TestApplicationConfigurationPolicy(t *testing.T) {
	for _, test := range []struct {
		mode, epoch string
		allowed     bool
		wantEpoch   int64
		invalid     bool
	}{
		{"", "", false, 0, false}, {"deployment", "", false, 0, false},
		{"deployment", "9", false, 9, false}, {"recovery", "2", false, 2, false},
		{"application", "9223372036854775807", true, 9223372036854775807, false},
		{"application", "", false, 0, true}, {"recovery", "", false, 0, true},
		{"application", "9223372036854775808", false, 0, true}, {"application", "0", false, 0, true},
		{"application", "-1", false, 0, true}, {"application", "+1", false, 0, true},
		{"recovery", " 2", false, 0, true}, {"unknown", "1", false, 0, true},
	} {
		policy, err := ParseApplicationConfigurationPolicy(test.mode, test.epoch)
		if test.invalid {
			if err != ErrApplicationConfigurationPolicy {
				t.Fatal("invalid policy accepted or exposed invalid input")
			}
		} else if err != nil || policy.AllowsApplication() != test.allowed || policy.Epoch() != test.wantEpoch {
			t.Fatalf("incorrect policy for mode %q, epoch %q", test.mode, test.epoch)
		}
	}
	t.Setenv("COYOTE_APPLICATION_CONFIG_MODE", "application")
	t.Setenv("COYOTE_APPLICATION_CONFIG_EPOCH", "4")
	if policy, err := LoadApplicationConfigurationPolicy(); err != nil || !policy.AllowsApplication() || policy.Epoch() != 4 {
		t.Fatal("policy not loaded from the environment")
	}
}

func TestApplicationConfigurationMountedKeyring(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "actual")
	link := filepath.Join(root, "mounted")
	valid := `{"version":1,"write_key_id":"test","keys":{"test":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`
	if err := os.WriteFile(file, []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("actual", link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COYOTE_APPLICATION_CONFIG_KEYRING_FILE", link)
	if ring, err := LoadApplicationConfigurationKeyring(); err != nil || ring.WriteKeyID() != "test" {
		t.Fatal("regular mounted keyring not loaded through symlink")
	}
	for _, path := range []string{"", root, filepath.Join(root, "sensitive marker")} {
		if ring, err := loadApplicationConfigurationKeyring(path); ring != nil || err != secret.ErrInvalidKeyring {
			t.Fatal("non-file accepted or path leaked")
		}
	}
	if err := os.WriteFile(file, []byte(valid+strings.Repeat(" ", 64*1024)), 0600); err != nil {
		t.Fatal(err)
	}
	if ring, err := LoadApplicationConfigurationKeyring(); ring != nil || err != secret.ErrInvalidKeyring {
		t.Fatal("unbounded keyring accepted")
	}
}
