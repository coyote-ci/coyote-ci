package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

const (
	maxLocalAuthRecoveryBytes   = 4 << 10
	RecoveryPasswordMemoryKiB   = 64 * 1024
	RecoveryPasswordIterations  = 3
	RecoveryPasswordParallelism = 4
	RecoveryPasswordSaltBytes   = 16
	RecoveryPasswordDigestBytes = 32
)

var (
	errLocalAuthRecovery    = errors.New("invalid local authentication recovery descriptor")
	errRecoveryPasswordHash = errors.New("invalid or unsupported recovery password hash")
	localRecoveryUsername   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	recoveryPHCPrefix       = fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$", RecoveryPasswordMemoryKiB, RecoveryPasswordIterations, RecoveryPasswordParallelism)
	recoveryPHCEncoding     = base64.RawStdEncoding.Strict()
)

type LocalAuthRecovery struct {
	AdministratorID uuid.UUID
	Username        string
	PasswordHash    string
	Generation      int64
}

func LoadMountedLocalAuthRecovery() (LocalAuthRecovery, error) {
	return LoadLocalAuthRecovery(os.Getenv("COYOTE_LOCAL_AUTH_RECOVERY_FILE"))
}

func (descriptor LocalAuthRecovery) Fingerprint() [32]byte {
	return sha256.Sum256(fmt.Appendf(nil, "coyote-local-auth-recovery-v1\x00%s\x00%s\x00%s\x00%d",
		descriptor.AdministratorID, descriptor.Username, descriptor.PasswordHash, descriptor.Generation))
}

func LoadLocalAuthRecovery(path string) (LocalAuthRecovery, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return LocalAuthRecovery{}, errLocalAuthRecovery
	}
	file, err := os.Open(path)
	if err != nil {
		return LocalAuthRecovery{}, errLocalAuthRecovery
	}
	defer func() { _ = file.Close() }()
	opened, statErr := file.Stat()
	if statErr != nil || !opened.Mode().IsRegular() {
		return LocalAuthRecovery{}, errLocalAuthRecovery
	}
	return ParseLocalAuthRecovery(file)
}

func ParseLocalAuthRecovery(reader io.Reader) (LocalAuthRecovery, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxLocalAuthRecoveryBytes+1))
	if err != nil || len(data) > maxLocalAuthRecoveryBytes {
		return LocalAuthRecovery{}, errLocalAuthRecovery
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc, trailing yaml.Node
	if decodeErr := decoder.Decode(&doc); decodeErr != nil || decoder.Decode(&trailing) != io.EOF || len(doc.Content) != 1 {
		return LocalAuthRecovery{}, errLocalAuthRecovery
	}
	mapping := doc.Content[0]
	if mapping.Kind != yaml.MappingNode || mapping.ShortTag() != "!!map" || len(mapping.Content) != 8 {
		return LocalAuthRecovery{}, errLocalAuthRecovery
	}
	fields := make(map[string]string, 4)
	for index := 0; index < len(mapping.Content); index += 2 {
		key, value := mapping.Content[index], mapping.Content[index+1]
		if _, duplicate := fields[key.Value]; duplicate || key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" || value.Kind != yaml.ScalarNode {
			return LocalAuthRecovery{}, errLocalAuthRecovery
		}
		var tag string
		switch key.Value {
		case "administrator_id", "username", "password_hash":
			tag = "!!str"
		case "generation":
			tag = "!!int"
		default:
			return LocalAuthRecovery{}, errLocalAuthRecovery
		}
		if value.ShortTag() != tag {
			return LocalAuthRecovery{}, errLocalAuthRecovery
		}
		fields[key.Value] = value.Value
	}
	admin, adminErr := uuid.Parse(fields["administrator_id"])
	generation, generationErr := strconv.ParseInt(fields["generation"], 10, 64)
	if adminErr != nil || admin == uuid.Nil || admin.String() != fields["administrator_id"] ||
		!localRecoveryUsername.MatchString(fields["username"]) || generationErr != nil || generation <= 0 ||
		strconv.FormatInt(generation, 10) != fields["generation"] {
		return LocalAuthRecovery{}, errLocalAuthRecovery
	}
	if _, _, hashErr := ParseRecoveryPasswordHash(fields["password_hash"]); hashErr != nil {
		return LocalAuthRecovery{}, errLocalAuthRecovery
	}
	return LocalAuthRecovery{AdministratorID: admin, Username: fields["username"], PasswordHash: fields["password_hash"], Generation: generation}, nil
}

func FormatRecoveryPasswordHash(salt [RecoveryPasswordSaltBytes]byte, digest [RecoveryPasswordDigestBytes]byte) string {
	return recoveryPHCPrefix + recoveryPHCEncoding.EncodeToString(salt[:]) + "$" + recoveryPHCEncoding.EncodeToString(digest[:])
}

func ParseRecoveryPasswordHash(hash string) ([]byte, []byte, error) {
	encoded, supported := strings.CutPrefix(hash, recoveryPHCPrefix)
	saltEnd := recoveryPHCEncoding.EncodedLen(RecoveryPasswordSaltBytes)
	digestLength := recoveryPHCEncoding.EncodedLen(RecoveryPasswordDigestBytes)
	if !supported || len(encoded) != saltEnd+1+digestLength || encoded[saltEnd] != '$' {
		return nil, nil, errRecoveryPasswordHash
	}
	salt, saltErr := recoveryPHCEncoding.DecodeString(encoded[:saltEnd])
	digest, digestErr := recoveryPHCEncoding.DecodeString(encoded[saltEnd+1:])
	if saltErr != nil || digestErr != nil || len(salt) != RecoveryPasswordSaltBytes || len(digest) != RecoveryPasswordDigestBytes {
		return nil, nil, errRecoveryPasswordHash
	}
	return salt, digest, nil
}
