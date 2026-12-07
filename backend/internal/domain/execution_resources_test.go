package domain

import "testing"

func TestResourceSnapshotIntegrity(t *testing.T) {
	resources := ExecutionResources{Profile: "large", CPUMillis: 4000, MemoryMiB: 8192}
	spec := ExecutionJobSpec{Version: 2, ExecutionKind: ExecutionKindShell, Resources: &resources}
	encoded, err := spec.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	job := ExecutionJob{SpecVersion: 2, ResolvedSpecJSON: encoded, SpecDigest: BuildSpecDigest(encoded)}
	if snapshot, snapshotErr := job.ResourceSnapshot(); snapshotErr != nil || *snapshot != resources {
		t.Fatal(snapshot, snapshotErr)
	}
	for _, corrupt := range []string{"", "{}", "null", "[", `{"version":2}`} {
		job.ResolvedSpecJSON = corrupt
		if _, snapshotErr := job.ResourceSnapshot(); snapshotErr == nil {
			t.Fatalf("accepted %q", corrupt)
		}
	}
	job.ResolvedSpecJSON = encoded
	job.SpecDigest = BuildSpecDigest("bad")
	if _, snapshotErr := job.ResourceSnapshot(); snapshotErr == nil {
		t.Fatal("accepted wrong digest")
	}
	job = ExecutionJob{SpecVersion: 1, ResolvedSpecJSON: `{"version":1}`}
	if snapshot, snapshotErr := job.ResourceSnapshot(); snapshot != nil || snapshotErr != nil {
		t.Fatal(snapshot, snapshotErr)
	}
}
