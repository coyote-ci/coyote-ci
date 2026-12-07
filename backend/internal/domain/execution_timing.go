package domain

import "time"

// ExecutionTiming captures provider-neutral timing facts for one execution job.
// A nil timestamp means the provider did not expose that phase boundary.
type ExecutionTiming struct {
	EvidenceUnavailableSince *time.Time                   `json:"evidence_unavailable_since,omitempty"`
	CleanupTarget            *WorkloadCleanupTarget       `json:"cleanup_target,omitempty"`
	Phases                   []ExecutionPhaseTiming       `json:"phases"`
	ObservedAllocation       *ObservedExecutionAllocation `json:"observed_allocation,omitempty"`
}

type WorkloadCleanupTarget struct {
	JobUID       string `json:"job_uid"`
	LaunchDigest string `json:"launch_digest"`
}

type ObservedExecutionAllocation struct {
	LaunchDigest string    `json:"launch_digest,omitempty"`
	PodUID       string    `json:"pod_uid"`
	JobUID       string    `json:"job_uid"`
	CPUMillis    int64     `json:"cpu_millis"`
	MemoryMiB    int64     `json:"memory_mib"`
	ObservedAt   time.Time `json:"observed_at"`
}

type ExecutionPhaseTiming struct {
	Name       string     `json:"name"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}
