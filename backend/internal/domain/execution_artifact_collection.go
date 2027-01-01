package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"math"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

const MaxExecutionArtifactScopeBytes = 1024 * 1024

type ExecutionArtifactPlan struct {
	Digest     string `json:"digest"`
	ScopeCount int    `json:"scope_count"`
}

type ExecutionArtifactDefinition struct {
	StepID       string                `json:"step_id,omitempty"`
	Patterns     []string              `json:"patterns"`
	Declarations []ArtifactDeclaration `json:"declarations,omitempty"`
}

func (definition ExecutionArtifactDefinition) Key() string {
	if definition.StepID == "" {
		return "build"
	}
	return definition.StepID
}

type ExecutionArtifactScopeRequest struct {
	PlanDigest string `json:"plan_digest"`
	Position   int    `json:"position"`
}

type ExecutionArtifactScope struct {
	ExecutionArtifactScopeRequest
	ExecutionArtifactDefinition
	Seal *ExecutionArtifactSummary `json:"seal,omitempty"`
}

type ExecutionArtifactScopeRef struct {
	PlanDigest string `json:"plan_digest"`
	ScopeKey   string `json:"scope_key"`
}

func (scope ExecutionArtifactScopeRef) Valid() bool {
	return ValidArtifactEvidenceDigest(scope.PlanDigest) && (scope.ScopeKey == "build" || uuid.Validate(scope.ScopeKey) == nil)
}

type ExecutionArtifactEntry struct {
	Ordinal     int64  `json:"ordinal"`
	LogicalPath string `json:"path"`
	Checksum    string `json:"sha256"`
	Size        int64  `json:"size"`
}

func (entry ExecutionArtifactEntry) Valid() bool {
	name := entry.LogicalPath
	return entry.Ordinal >= 0 && entry.Size >= 0 && entry.Size < math.MaxInt64 && ValidArtifactEvidenceDigest(entry.Checksum) &&
		name != "" && name != "." && name != ".." && !strings.HasPrefix(name, "../") && !path.IsAbs(name) && path.Clean(name) == name &&
		strings.TrimSpace(name) == name && !strings.ContainsAny(name, "\\\x00") && utf8.ValidString(name)
}

type ExecutionArtifactUpload struct {
	ExecutionArtifactScopeRef
	ExecutionArtifactEntry
}

type ExecutionArtifactAck struct {
	ExecutionArtifactUpload
	ArtifactID string `json:"artifact_id"`
}

type ExecutionArtifactSummary struct {
	Count  int64  `json:"count"`
	Digest string `json:"digest"`
}

type ExecutionArtifactSeal struct {
	ExecutionArtifactScopeRef
	ExecutionArtifactSummary
}

func ValidArtifactEvidenceDigest(digest string) bool {
	return executionLauncherArgsDigestPattern.MatchString(digest)
}

func NewExecutionArtifactDigest(purpose string) hash.Hash {
	digest := sha256.New()
	_, _ = digest.Write([]byte("coyote-artifact-" + purpose + "-v1\n"))
	return digest
}

func ExecutionArtifactDigestHex(digest hash.Hash) string {
	return hex.EncodeToString(digest.Sum(nil))
}

func AppendExecutionArtifactEntry(digest hash.Hash, entry ExecutionArtifactEntry) {
	_ = json.NewEncoder(digest).Encode(entry)
}

func AppendExecutionArtifactSeal(digest hash.Hash, seal ExecutionArtifactSeal) {
	_ = json.NewEncoder(digest).Encode(seal)
}
