package auth

import (
	"bytes"
	"strings"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/platform/config"
)

const recoveryPHCFixture = "$argon2id$v=19$m=65536,t=3,p=4$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func TestRecoveryPasswordHashAndVerify(t *testing.T) {
	password := []byte("a local recovery passphrase")
	first, err := HashRecoveryPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	second, err := HashRecoveryPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	firstSalt, firstDigest, err := config.ParseRecoveryPasswordHash(first)
	if err != nil || len(firstSalt) != 16 || len(firstDigest) != 32 {
		t.Fatal("generated hash does not have the supported PHC format")
	}
	secondSalt, _, err := config.ParseRecoveryPasswordHash(second)
	if err != nil || bytes.Equal(firstSalt, secondSalt) {
		t.Fatal("hashes must have distinct random salts")
	}
	for _, tc := range []struct {
		name     string
		password []byte
		want     bool
	}{
		{"correct", password, true},
		{"incorrect", []byte("an incorrect passphrase"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			matches, verifyErr := VerifyRecoveryPassword(tc.password, first)
			if verifyErr != nil || matches != tc.want {
				t.Fatalf("verification = %t, %v; want %t, nil", matches, verifyErr, tc.want)
			}
		})
	}
}

func TestParseRecoveryPasswordHash(t *testing.T) {
	salt, digest, err := config.ParseRecoveryPasswordHash(recoveryPHCFixture)
	if err != nil || config.FormatRecoveryPasswordHash([16]byte(salt), [32]byte(digest)) != recoveryPHCFixture {
		t.Fatal("canonical PHC did not round trip")
	}
	for _, tc := range []struct {
		name string
		old  string
		new  string
	}{
		{"algorithm", "argon2id", "argon2i"},
		{"version", "v=19", "v=16"},
		{"memory", "m=65536", "m=4294967295"},
		{"low memory", "m=65536", "m=1"},
		{"iterations", "t=3", "t=0"},
		{"excessive iterations", "t=3", "t=4294967295"},
		{"parallelism", "p=4", "p=255"},
		{"parameter order", "m=65536,t=3,p=4", "t=3,p=4,m=65536"},
		{"noncanonical parameter", "t=3", "t=03"},
		{"short salt", "$AAAA", "$AAA"},
		{"bad salt alphabet", "$AAAA", "$-AAA"},
		{"salt with newline", "$AAAA", "$\nAAA"},
		{"noncanonical salt bits", "AA$", "AB$"},
		{"missing separator", "AA$", "AAA"},
		{"padded digest", strings.Repeat("A", 43), strings.Repeat("A", 42) + "="},
		{"oversized digest", strings.Repeat("A", 43), strings.Repeat("A", 2048)},
		{"noncanonical digest bits", strings.Repeat("A", 43), strings.Repeat("A", 42) + "B"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			malformed := strings.Replace(recoveryPHCFixture, tc.old, tc.new, 1)
			_, _, parseErr := config.ParseRecoveryPasswordHash(malformed)
			if parseErr == nil || parseErr.Error() != "invalid or unsupported recovery password hash" {
				t.Fatal("invalid PHC must return a sanitized hash error")
			}
			if matches, verifyErr := VerifyRecoveryPassword([]byte("a valid-length password"), malformed); matches || verifyErr != parseErr {
				t.Fatal("verification must reject invalid PHC with a sanitized hash error")
			}
		})
	}
}

func TestRecoveryPasswordBounds(t *testing.T) {
	for _, size := range []int{0, MinRecoveryPasswordBytes - 1, MaxRecoveryPasswordBytes + 1} {
		password := bytes.Repeat([]byte{'x'}, size)
		if hash, hashErr := HashRecoveryPassword(password); hash != "" || hashErr != errRecoveryPasswordLength {
			t.Fatalf("hashing did not reject password size %d", size)
		}
		if matches, verifyErr := VerifyRecoveryPassword(password, recoveryPHCFixture); matches || verifyErr != errRecoveryPasswordLength {
			t.Fatalf("verification did not reject password size %d", size)
		}
	}
	for _, size := range []int{MinRecoveryPasswordBytes, MaxRecoveryPasswordBytes} {
		if _, hashErr := HashRecoveryPassword(bytes.Repeat([]byte{'x'}, size)); hashErr != nil {
			t.Fatalf("hashing rejected password size %d: %v", size, hashErr)
		}
	}
}

func BenchmarkHashRecoveryPassword(b *testing.B) {
	password := []byte("a local recovery passphrase")
	for b.Loop() {
		if _, hashErr := HashRecoveryPassword(password); hashErr != nil {
			b.Fatal(hashErr)
		}
	}
}
