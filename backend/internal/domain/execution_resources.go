package domain

import (
	"encoding/json"
	"errors"
	"regexp"
)

var profileName = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

func ValidResourceProfileName(name string) bool {
	return len(name) <= 63 && profileName.MatchString(name)
}

type ExecutionResources struct {
	Profile   string `json:"profile"`
	CPUMillis int64  `json:"cpu_millis"`
	MemoryMiB int64  `json:"memory_mib"`
}

func (resources ExecutionResources) Valid() bool {
	return ValidResourceProfileName(resources.Profile) && resources.CPUMillis >= 100 && resources.CPUMillis <= 128000 && resources.MemoryMiB >= 128 && resources.MemoryMiB <= 1048576
}

func (job ExecutionJob) ResourceSnapshot() (*ExecutionResources, error) {
	var spec ExecutionJobSpec
	if job.ResolvedSpecJSON != "" {
		if err := json.Unmarshal([]byte(job.ResolvedSpecJSON), &spec); err != nil {
			return nil, errors.New("invalid durable execution specification")
		}
	}
	if job.SpecVersion < 2 && spec.Version < 2 && spec.Resources == nil {
		return nil, nil
	}
	if job.SpecVersion != 2 || spec.Version != 2 || spec.Resources == nil || !spec.Resources.Valid() || spec.ExecutionKind != ExecutionKindShell {
		return nil, errors.New("missing or invalid durable execution resources")
	}
	canonical, err := spec.ToJSON()
	if err != nil || job.SpecDigest == nil || *BuildSpecDigest(canonical) != *job.SpecDigest {
		return nil, errors.New("durable execution resource digest mismatch")
	}
	return spec.Resources, nil
}
