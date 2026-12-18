package secret

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

const maxKeyringBytes = 64 * 1024
const MaxCredentialBytes = 65536

var (
	ErrInvalidKeyring               = errors.New("invalid application configuration keyring")
	ErrCredentialCipher             = errors.New("application configuration credential cannot be encrypted or decrypted")
	ErrCredentialReadKeyUnavailable = fmt.Errorf("%w: read key unavailable", ErrCredentialCipher)
	credentialKeyID                 = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

type CredentialCipher struct {
	writeKeyID string
	keys       map[string]cipher.AEAD
}

func ParseKeyring(reader io.Reader) (*CredentialCipher, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxKeyringBytes+1))
	defer clear(data)
	if err != nil || len(data) > maxKeyringBytes || !utf8.Valid(data) {
		return nil, ErrInvalidKeyring
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	result := &CredentialCipher{keys: make(map[string]cipher.AEAD)}
	validVersion := false
	valid := keyringObject(decoder, func(field string) bool {
		switch field {
		case "version":
			value, tokenErr := decoder.Token()
			validVersion = tokenErr == nil && value == json.Number("1")
			return validVersion
		case "write_key_id":
			result.writeKeyID = keyringString(decoder)
			return credentialKeyID.MatchString(result.writeKeyID)
		case "keys":
			return keyringObject(decoder, func(keyID string) bool {
				if !credentialKeyID.MatchString(keyID) {
					return false
				}
				encoded := keyringString(decoder)
				key, decodeErr := base64.StdEncoding.Strict().DecodeString(encoded)
				defer clear(key)
				if decodeErr != nil || len(key) != 32 || base64.StdEncoding.EncodeToString(key) != encoded {
					return false
				}
				block, blockErr := aes.NewCipher(key)
				if blockErr != nil {
					return false
				}
				aead, aeadErr := cipher.NewGCM(block)
				if aeadErr != nil {
					return false
				}
				result.keys[keyID] = aead
				return true
			})
		default:
			return false
		}
	})
	if !valid || !validVersion || result.keys[result.writeKeyID] == nil {
		return nil, ErrInvalidKeyring
	}
	if _, trailingErr := decoder.Token(); trailingErr != io.EOF {
		return nil, ErrInvalidKeyring
	}
	return result, nil
}

func keyringObject(decoder *json.Decoder, visit func(string) bool) bool {
	decoder.UseNumber()
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	for decoder.More() {
		name := keyringString(decoder)
		if name == "" || seen[name] || !visit(name) {
			return false
		}
		seen[name] = true
	}
	closing, err := decoder.Token()
	return err == nil && closing == json.Delim('}')
}

func keyringString(decoder *json.Decoder) string {
	value, err := decoder.Token()
	text, ok := value.(string)
	if err != nil || !ok {
		return ""
	}
	return text
}

func (ring *CredentialCipher) WriteKeyID() string {
	return ring.writeKeyID
}

func (ring *CredentialCipher) Encrypt(groupID uuid.UUID, slot string, plaintext []byte) (domain.EncryptedApplicationCredential, error) {
	if groupID == uuid.Nil || !domain.ValidApplicationConfigurationName(slot) || len(plaintext) == 0 || len(plaintext) > MaxCredentialBytes {
		return domain.EncryptedApplicationCredential{}, ErrCredentialCipher
	}
	aead := ring.keys[ring.writeKeyID]
	if aead == nil {
		return domain.EncryptedApplicationCredential{}, ErrCredentialCipher
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return domain.EncryptedApplicationCredential{}, ErrCredentialCipher
	}
	return domain.EncryptedApplicationCredential{
		FormatVersion: 1, KeyID: ring.writeKeyID, Nonce: nonce,
		Ciphertext: aead.Seal(nil, nonce, plaintext, credentialAAD(groupID, slot, ring.writeKeyID)),
	}, nil
}

func (ring *CredentialCipher) Decrypt(groupID uuid.UUID, slot string, envelope domain.EncryptedApplicationCredential) ([]byte, error) {
	if groupID == uuid.Nil || !domain.ValidApplicationConfigurationName(slot) || !envelope.Valid() {
		return nil, ErrCredentialCipher
	}
	aead := ring.keys[envelope.KeyID]
	if aead == nil {
		return nil, ErrCredentialReadKeyUnavailable
	}
	plaintext, err := aead.Open(nil, envelope.Nonce, envelope.Ciphertext, credentialAAD(groupID, slot, envelope.KeyID))
	if err != nil {
		return nil, ErrCredentialCipher
	}
	return plaintext, nil
}

func credentialAAD(groupID uuid.UUID, slot, keyID string) []byte {
	aad := append([]byte("coyote/application-configuration/credential/v1\x00"), groupID[:]...)
	aad = append(aad, byte(len(slot)))
	aad = append(aad, slot...)
	aad = append(aad, byte(len(keyID)))
	return append(aad, keyID...)
}
