package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/google/uuid"
)

const localRecoveryTestID = "727df491-197d-4191-a908-8e796c2835ed"
const localRecoveryTestHash = "$argon2id$v=19$m=65536,t=3,p=4$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
const localRecoveryTestYAML = "administrator_id: " + localRecoveryTestID + "\nusername: break-glass_admin\npassword_hash: '" + localRecoveryTestHash + "'\ngeneration: 3\n"

func TestParseLocalAuthRecovery(t *testing.T) {
	for _, descriptor := range []string{
		localRecoveryTestYAML,
		localRecoveryTestYAML + "#" + strings.Repeat("x", maxLocalAuthRecoveryBytes-len(localRecoveryTestYAML)-1),
	} {
		parsed, err := ParseLocalAuthRecovery(strings.NewReader(descriptor))
		if err != nil {
			t.Fatal(err)
		}
		if parsed.AdministratorID != uuid.MustParse(localRecoveryTestID) || parsed.Username != "break-glass_admin" || parsed.PasswordHash != localRecoveryTestHash || parsed.Generation != 3 {
			t.Fatal("descriptor fields did not round trip")
		}
	}
}

func TestParseLocalAuthRecoveryInvalid(t *testing.T) {
	for _, tc := range []struct {
		name string
		old  string
		new  string
	}{
		{"empty", localRecoveryTestYAML, ""},
		{"missing administrator ID", "administrator_id: " + localRecoveryTestID + "\n", ""},
		{"missing username", "username: break-glass_admin\n", ""},
		{"missing password hash", "password_hash: '" + localRecoveryTestHash + "'\n", ""},
		{"missing generation", "generation: 3\n", ""},
		{"unknown field", "username:", "user:"},
		{"duplicate field", "generation: 3", "username: other"},
		{"malformed YAML", "generation: 3", "generation: [3"},
		{"not a mapping", localRecoveryTestYAML, "- administrator_id"},
		{"custom root tag", localRecoveryTestYAML, "!secret\n" + localRecoveryTestYAML},
		{"non-string key", "username:", "1:"},
		{"non-scalar value", "break-glass_admin", "[break-glass_admin]"},
		{"alias value", localRecoveryTestID, "&id " + localRecoveryTestID},
		{"invalid UUID", localRecoveryTestID, "not-a-uuid"},
		{"nil UUID", localRecoveryTestID, uuid.Nil.String()},
		{"noncanonical UUID", localRecoveryTestID, strings.ReplaceAll(localRecoveryTestID, "-", "")},
		{"empty username", "break-glass_admin", "''"},
		{"invalid username", "break-glass_admin", "Break Glass"},
		{"oversized username", "break-glass_admin", strings.Repeat("x", 65)},
		{"null hash", "'" + localRecoveryTestHash + "'", "null"},
		{"invalid hash", localRecoveryTestHash, "sensitive-invalid-hash"},
		{"unsupported cost", "t=3", "t=9999999"},
		{"zero generation", "generation: 3", "generation: 0"},
		{"negative generation", "generation: 3", "generation: -3"},
		{"overflowing generation", "generation: 3", "generation: 9223372036854775808"},
		{"non-integer generation", "generation: 3", "generation: '3'"},
		{"non-decimal generation", "generation: 3", "generation: 0x3"},
		{"additional document", "generation: 3\n", "generation: 3\n---\n{}\n"},
		{"empty trailing document", "generation: 3\n", "generation: 3\n---\n"},
		{"trailing invalid content", "generation: 3\n", "generation: 3\n...\n[\n"},
		{"oversized descriptor", "generation: 3\n", "generation: 3\n#" + strings.Repeat("x", maxLocalAuthRecoveryBytes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			descriptor := strings.Replace(localRecoveryTestYAML, tc.old, tc.new, 1)
			if tc.name == "alias value" {
				descriptor = strings.Replace(descriptor, "break-glass_admin", "*id", 1)
			}
			parsed, err := ParseLocalAuthRecovery(strings.NewReader(descriptor))
			if err != errLocalAuthRecovery || parsed != (LocalAuthRecovery{}) {
				t.Fatal("expected only a sanitized descriptor error")
			}
		})
	}
	if _, err := ParseLocalAuthRecovery(iotest.ErrReader(os.ErrPermission)); err != errLocalAuthRecovery {
		t.Fatal("read failure did not return a sanitized descriptor error")
	}
}

func TestLoadLocalAuthRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "recovery.yaml")
	if writeErr := os.WriteFile(path, []byte(localRecoveryTestYAML), 0o400); writeErr != nil {
		t.Fatal(writeErr)
	}
	mountPath := filepath.Join(dir, "mounted-recovery.yaml")
	if symlinkErr := os.Symlink(path, mountPath); symlinkErr != nil {
		t.Fatal(symlinkErr)
	}
	if parsed, loadErr := LoadLocalAuthRecovery(mountPath); loadErr != nil || parsed.Generation != 3 {
		t.Fatal("could not read the mounted descriptor")
	}
	for _, invalidPath := range []string{dir, filepath.Join(dir, "missing.yaml")} {
		if _, loadErr := LoadLocalAuthRecovery(invalidPath); loadErr != errLocalAuthRecovery {
			t.Fatal("expected a sanitized descriptor load error")
		}
	}
}
