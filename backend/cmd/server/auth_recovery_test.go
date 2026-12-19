package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coyote-ci/coyote-ci/backend/internal/auth"
)

const testAuthRecoveryPassword = "a local recovery passphrase"

func TestAuthRecoveryCommandWritesProtectedHash(t *testing.T) {
	output := filepath.Join(t.TempDir(), "recovery.phc")
	var prompts []string
	password := []byte(testAuthRecoveryPassword)
	confirmation := []byte(testAuthRecoveryPassword)
	prompt := func() ([]byte, error) {
		return confirmAuthRecoveryPassword(func(prompt string) ([]byte, error) {
			prompts = append(prompts, prompt)
			if len(prompts) == 1 {
				return password, nil
			}
			return confirmation, nil
		})
	}
	if commandErr := runAuthRecoveryCommand([]string{"hash", "--output", output}, prompt); commandErr != nil {
		t.Fatal(commandErr)
	}
	if !slices.Equal(prompts, []string{"Recovery password: ", "Confirm recovery password: "}) {
		t.Fatal("expected two credential-free prompts")
	}
	if !bytes.Equal(password, make([]byte, len(password))) || !bytes.Equal(confirmation, make([]byte, len(confirmation))) {
		t.Fatal("password buffers were not cleared")
	}
	info, err := os.Stat(output)
	if err != nil || info.Mode().Perm()&0o077 != 0 || info.Mode().Perm()&0o600 != 0o600 {
		t.Fatal("expected an owner-only read/write output file")
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal("could not read protected test output")
	}
	hash, hasNewline := strings.CutSuffix(string(data), "\n")
	if matches, verifyErr := auth.VerifyRecoveryPassword([]byte(testAuthRecoveryPassword), hash); !hasNewline || verifyErr != nil || !matches {
		t.Fatal("output was not a canonical hash of the confirmed password")
	}
}

func TestAuthRecoveryCommandRejectsInvalidInvocation(t *testing.T) {
	for _, args := range [][]string{
		nil, {"initialize"}, {"hash"}, {"hash", "--output", ""}, {"hash", "--output", "-"},
		{"hash", "--output", "test.phc", testAuthRecoveryPassword},
	} {
		if commandErr := runAuthRecoveryCommand(args, func() ([]byte, error) {
			t.Fatal("invalid arguments must not prompt for a password")
			return nil, nil
		}); commandErr != errAuthRecoveryUsage {
			t.Fatal("invalid arguments must return sanitized usage")
		}
	}
}

func TestAuthRecoveryCommandRejectsInvalidPasswords(t *testing.T) {
	output := filepath.Join(t.TempDir(), "recovery.phc")
	for _, tc := range []struct {
		name   string
		first  string
		second string
		want   string
	}{
		{"mismatch", testAuthRecoveryPassword, "a different recovery passphrase", errAuthRecoveryMismatch.Error()},
		{"too short", "short", "short", "recovery password must be 15 to 1024 bytes"},
		{"too long", strings.Repeat("x", 1025), strings.Repeat("x", 1025), "recovery password must be 15 to 1024 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := func() ([]byte, error) {
				return confirmAuthRecoveryPassword(func(prompt string) ([]byte, error) {
					if prompt == "Recovery password: " {
						return []byte(tc.first), nil
					}
					return []byte(tc.second), nil
				})
			}
			if commandErr := runAuthRecoveryCommand([]string{"hash", "--output", output}, prompt); commandErr == nil || commandErr.Error() != tc.want {
				t.Fatal("expected a sanitized password validation error")
			}
			if _, statErr := os.Stat(output); !os.IsNotExist(statErr) {
				t.Fatal("invalid password must not create an output file")
			}
		})
	}
}

func TestAuthRecoveryCommandDoesNotOverwrite(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.phc")
	if writeErr := os.WriteFile(existing, []byte("unchanged"), 0o644); writeErr != nil {
		t.Fatal(writeErr)
	}
	link := filepath.Join(dir, "link.phc")
	if symlinkErr := os.Symlink(existing, link); symlinkErr != nil {
		t.Fatal(symlinkErr)
	}
	missing := filepath.Join(dir, "missing.phc")
	dangling := filepath.Join(dir, "dangling.phc")
	if symlinkErr := os.Symlink(missing, dangling); symlinkErr != nil {
		t.Fatal(symlinkErr)
	}
	for _, output := range []string{existing, link, dangling, dir} {
		if commandErr := runAuthRecoveryCommand([]string{"hash", "--output", output}, func() ([]byte, error) {
			return []byte(testAuthRecoveryPassword), nil
		}); commandErr != errAuthRecoveryOutput {
			t.Fatal("expected a sanitized error when the output name is taken")
		}
	}
	data, err := os.ReadFile(existing)
	if err != nil || string(data) != "unchanged" {
		t.Fatal("existing output was altered")
	}
	if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
		t.Fatal("dangling output symlink was followed")
	}
}

type failingAuthRecoveryOutput struct {
	size        int
	writeErr    error
	truncateErr error
	closeErr    error
	truncated   bool
	closed      bool
}

func (file *failingAuthRecoveryOutput) Write(data []byte) (int, error) {
	written := len(data)
	if file.truncated || file.closed {
		panic("write after truncate or close")
	}
	if file.closeErr == nil {
		written--
	}
	file.size = written
	return written, file.writeErr
}

func (file *failingAuthRecoveryOutput) Truncate(size int64) error {
	if file.closed || size != 0 {
		panic("expected truncate to zero before close")
	}
	file.truncated = true
	if file.truncateErr == nil {
		file.size = int(size)
	}
	return file.truncateErr
}

func (file *failingAuthRecoveryOutput) Close() error {
	file.closed = true
	return file.closeErr
}

func TestAuthRecoveryIncompleteOutput(t *testing.T) {
	const fakeHash = "sensitive test hash"
	underlying := errors.New("underlying I/O details: " + fakeHash)
	for _, tc := range []struct {
		name      string
		file      failingAuthRecoveryOutput
		truncated bool
		finalSize int
	}{
		{"failed write", failingAuthRecoveryOutput{writeErr: underlying}, true, 0},
		{"short write", failingAuthRecoveryOutput{}, true, 0},
		{"failed truncate", failingAuthRecoveryOutput{writeErr: underlying, truncateErr: underlying}, true, len(fakeHash)},
		{"failed close", failingAuthRecoveryOutput{closeErr: underlying}, false, len(fakeHash) + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := tc.file
			if writeErr := writeAuthRecoveryHash(&file, fakeHash); writeErr != errAuthRecoveryIncompleteOutput {
				t.Fatal("expected only the sanitized incomplete-output warning")
			}
			if !file.closed || file.truncated != tc.truncated || file.size != tc.finalSize {
				t.Fatal("unexpected handling of incomplete output")
			}
		})
	}
}

func TestReadAuthRecoveryPasswordLine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{"return", "password\r", "password"},
		{"backspace", "password!\x7f\n", "password"},
		{"unicode backspace", "password\xc3\xa9\b\n", "password"},
		{"maximum", strings.Repeat("x", auth.MaxRecoveryPasswordBytes) + "\n", strings.Repeat("x", auth.MaxRecoveryPasswordBytes)},
		{"oversized", strings.Repeat("x", auth.MaxRecoveryPasswordBytes+1) + "\b\n", ""},
		{"invalid control", "secret\t\n", ""},
		{"interrupt", "secret\x03", ""},
		{"eof control", "secret\x04", ""},
		{"incomplete", "secret", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line, err := readAuthRecoveryPasswordLine(strings.NewReader(tc.input))
			if tc.want == "" {
				if line != nil || err != errAuthRecoveryInput {
					t.Fatal("expected only a sanitized input error")
				}
			} else if err != nil || string(line) != tc.want {
				t.Fatal("password input was not read correctly")
			}
		})
	}
}

func TestAuthRecoveryServerDispatch(t *testing.T) {
	if len(os.Args) > 3 && os.Args[2] == "--" && os.Args[3] == "auth-recovery-test-child" {
		os.Args = append(os.Args[:1:1], os.Args[4:]...)
		main()
		return
	}
	output := filepath.Join(t.TempDir(), "recovery.phc")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"offline usage", []string{"auth-recovery", "initialize"}, errAuthRecoveryUsage.Error()},
		{"offline terminal required", []string{"auth-recovery", "hash", "--output", output}, errAuthRecoveryTerminal.Error()},
		{"ordinary startup", nil, "invalid execution profile catalog"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			childArgs := append([]string{"-test.run=^TestAuthRecoveryServerDispatch$", "--", "auth-recovery-test-child"}, tc.args...)
			child := exec.CommandContext(ctx, os.Args[0], childArgs...)
			child.Env = append(os.Environ(), "COYOTE_EXECUTION_PROFILES_JSON={")
			output, err := child.CombinedOutput()
			if err == nil || !strings.Contains(string(output), tc.want) {
				t.Fatalf("unexpected dispatch result: error=%v, output=%s", err, output)
			}
		})
	}
}
