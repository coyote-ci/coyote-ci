package secret

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

func TestApplicationConfigurationAAD(t *testing.T) {
	group := uuid.MustParse("00112233-4455-6677-8899-aabbccddeeff")
	want := "636f796f74652f6170706c69636174696f6e2d636f6e66696775726174696f6e2f63726564656e7469616c2f76310000112233445566778899aabbccddeeff06636c69656e74054b65792e31"
	if got := hex.EncodeToString(credentialAAD(group, "client", "Key.1")); got != want {
		t.Fatalf("AAD = %s; want %s", got, want)
	}
}

func TestApplicationConfigurationCipher(t *testing.T) {
	first := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	second := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	parse := func(write, keys string) *CredentialCipher {
		t.Helper()
		ring, err := ParseKeyring(strings.NewReader(`{"version":1,"write_key_id":"` + write + `","keys":{` + keys + `}}`))
		if err != nil {
			t.Fatal(err)
		}
		return ring
	}
	oldKey, newKey := `"old":"`+first+`"`, `"new":"`+second+`"`
	old := parse("old", oldKey)
	updated := parse("new", oldKey+","+newKey)
	group := uuid.New()
	plain := []byte("synthetic credential")
	firstEnvelope, err := old.Encrypt(group, "client", plain)
	if err != nil {
		t.Fatal(err)
	}
	secondEnvelope, err := old.Encrypt(group, "client", plain)
	if err != nil || bytes.Equal(firstEnvelope.Nonce, secondEnvelope.Nonce) || bytes.Equal(firstEnvelope.Ciphertext, secondEnvelope.Ciphertext) {
		t.Fatal("encryption did not use independent nonces")
	}
	if opened, openErr := updated.Decrypt(group, "client", firstEnvelope); openErr != nil || !bytes.Equal(opened, plain) {
		t.Fatal("rotated keyring could not open old envelope")
	}
	rewritten, err := updated.Encrypt(group, "client", plain)
	if err != nil || rewritten.KeyID != updated.WriteKeyID() || rewritten.KeyID != "new" {
		t.Fatal("did not encrypt with the write key")
	}
	tampered := firstEnvelope
	tampered.Ciphertext = bytes.Clone(firstEnvelope.Ciphertext)
	tampered.Ciphertext[0] ^= 1
	badFormat, badNonce, badKeyID, badCiphertext, relabelled := firstEnvelope, firstEnvelope, firstEnvelope, firstEnvelope, firstEnvelope
	badFormat.FormatVersion, badNonce.Nonce, badKeyID.KeyID, badCiphertext.Ciphertext, relabelled.KeyID = 2, nil, "bad id", nil, "alias"
	for _, test := range []struct {
		name     string
		ring     *CredentialCipher
		id       uuid.UUID
		slot     string
		envelope domain.EncryptedApplicationCredential
	}{
		{"group", updated, uuid.New(), "client", firstEnvelope},
		{"nil group", updated, uuid.Nil, "client", firstEnvelope},
		{"slot", updated, group, "other", firstEnvelope},
		{"invalid slot", updated, group, "!", firstEnvelope},
		{"tamper", updated, group, "client", tampered},
		{"format", updated, group, "client", badFormat},
		{"nonce", updated, group, "client", badNonce},
		{"key ID", updated, group, "client", badKeyID},
		{"ciphertext", updated, group, "client", badCiphertext},
		{"missing key", old, group, "client", rewritten},
		{"wrong key", parse("old", `"old":"`+second+`"`), group, "client", firstEnvelope},
		{"relabelled key", parse("alias", `"alias":"`+first+`"`), group, "client", relabelled},
	} {
		t.Run(test.name, func(t *testing.T) {
			if value, openErr := test.ring.Decrypt(test.id, test.slot, test.envelope); value != nil || !errors.Is(openErr, ErrCredentialCipher) {
				t.Fatal("invalid envelope accepted or error not sanitized")
			}
		})
	}
	for _, size := range []int{0, MaxCredentialBytes, MaxCredentialBytes + 1} {
		if envelope, encryptErr := old.Encrypt(group, "client", make([]byte, size)); (encryptErr == nil) != (size == MaxCredentialBytes) || (encryptErr == nil && !envelope.Valid()) {
			t.Fatalf("unexpected result for plaintext length %d", size)
		}
	}
}

func TestApplicationConfigurationKeyringStrict(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	valid := `{"version":1,"write_key_id":"key","keys":{"key":"` + key + `"}}`
	for _, raw := range []string{
		``, `[]`, `null`, `{"version":1}`, valid + ` true`, valid + ` {`,
		strings.Replace(valid, `"version":1`, `"version":2`, 1),
		strings.Replace(valid, `"version":1`, `"version":1.0`, 1),
		strings.Replace(valid, `"version":1`, `"version":"1"`, 1),
		strings.Replace(valid, `"version":1`, `"version":null`, 1),
		strings.Replace(valid, `"version":1`, `"version":1,"versio\u006e":1`, 1),
		strings.Replace(valid, `"version":1`, `"version":1,"unknown":"sensitive marker"`, 1),
		strings.Replace(valid, `"key":"`, `"k\u0065y":"`+key+`","key":"`, 1),
		strings.Replace(valid, `"keys":{`, `"keys":null,"other":{`, 1),
		strings.Replace(valid, `"key","keys"`, `null,"keys"`, 1),
		strings.Replace(valid, `"key","keys"`, `"missing","keys"`, 1),
		strings.ReplaceAll(valid, `"key"`, `"invalid key"`),
		strings.Replace(valid, `"`+key+`"`, `null`, 1),
		strings.Replace(valid, key, strings.TrimSuffix(key, "="), 1),
		strings.Replace(valid, key, key[:4]+`\n`+key[4:], 1),
		strings.Replace(valid, key, "AA==", 1),
		valid + strings.Repeat(" ", maxKeyringBytes),
	} {
		if ring, err := ParseKeyring(strings.NewReader(raw)); ring != nil || err != ErrInvalidKeyring {
			t.Fatal("malformed keyring accepted or error not sanitized")
		}
	}
}
