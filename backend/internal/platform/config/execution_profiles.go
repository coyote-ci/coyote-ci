package config

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/google/uuid"
)

type ExecutionProfile struct {
	CPUMillis  int64    `json:"cpu_millis"`
	MemoryMiB  int64    `json:"memory_mib"`
	ProjectIDs []string `json:"project_ids"`
}

type ExecutionProfiles map[string]ExecutionProfile

func LoadExecutionProfiles() (ExecutionProfiles, string, error) {
	catalog, err := ParseExecutionProfiles(os.Getenv("COYOTE_EXECUTION_PROFILES_JSON"))
	if err != nil {
		return nil, "", err
	}
	encoded, err := json.Marshal(catalog)
	if err != nil {
		return nil, "", err
	}
	return catalog, fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

func ParseExecutionProfiles(raw string) (ExecutionProfiles, error) {
	if raw == "" {
		return ExecutionProfiles{}, nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	profiles := ExecutionProfiles{}
	err := decodeProfileObject(decoder, func(name string) error {
		if !domain.ValidResourceProfileName(name) {
			return errors.New("invalid execution profile name")
		}
		var profile ExecutionProfile
		fieldErr := decodeProfileObject(decoder, func(key string) error {
			switch key {
			case "cpu_millis":
				return decoder.Decode(&profile.CPUMillis)
			case "memory_mib":
				return decoder.Decode(&profile.MemoryMiB)
			case "project_ids":
				return decoder.Decode(&profile.ProjectIDs)
			default:
				return errors.New("unknown execution profile property")
			}
		})
		if fieldErr != nil || profile.ProjectIDs == nil || !profile.snapshot(name).Valid() {
			return fmt.Errorf("invalid quantities, grants or properties for profile %q", name)
		}
		seen := map[string]bool{}
		for _, id := range profile.ProjectIDs {
			parsed, parseErr := uuid.Parse(id)
			if parseErr != nil || parsed == uuid.Nil || parsed.String() != id || seen[id] {
				return fmt.Errorf("invalid or repeated project grant for profile %q", name)
			}
			seen[id] = true
		}
		profiles[name] = profile
		return nil
	})
	if err != nil {
		return nil, err
	}
	if _, trailingErr := decoder.Token(); trailingErr != io.EOF {
		return nil, errors.New("unexpected data after execution profile catalog")
	}
	return profiles, nil
}

func decodeProfileObject(decoder *json.Decoder, read func(string) error) error {
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return errors.New("expected execution profile JSON object")
	}
	seen := map[string]bool{}
	for decoder.More() {
		key, keyErr := decoder.Token()
		name, ok := key.(string)
		if keyErr != nil || !ok || seen[name] {
			return errors.New("invalid or duplicate execution profile key")
		}
		seen[name] = true
		if valueErr := read(name); valueErr != nil {
			return valueErr
		}
	}
	_, err = decoder.Token()
	return err
}

func (profile ExecutionProfile) snapshot(name string) domain.ExecutionResources {
	return domain.ExecutionResources{Profile: name, CPUMillis: profile.CPUMillis, MemoryMiB: profile.MemoryMiB}
}

func (profiles ExecutionProfiles) Resolve(projectID, name string) (domain.ExecutionResources, error) {
	profile, ok := profiles[name]
	if ok {
		for _, grant := range profile.ProjectIDs {
			if projectID == grant {
				return profile.snapshot(name), nil
			}
		}
	}
	return domain.ExecutionResources{}, fmt.Errorf("resource profile %q is not available to this project", name)
}

func (profiles ExecutionProfiles) AuthorizeReplay(projectID string, prior domain.ExecutionResources) error {
	current, err := profiles.Resolve(projectID, prior.Profile)
	if err != nil || !prior.Valid() || current.CPUMillis < prior.CPUMillis || current.MemoryMiB < prior.MemoryMiB {
		return fmt.Errorf("original allocation for profile %q is no longer authorized; start a fresh build to resolve current resources", prior.Profile)
	}
	return nil
}
