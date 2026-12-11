package observability

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

func TestExecutionLifecycleOmitsUnsafeAndMissingFields(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	LogExecutionLifecycle("INFO", "build_queued", "control_plane", append(ExecutionIdentity{BuildID: "build-1"}.Fields(),
		LifecycleValue("missing", ""),
		LifecycleValue("oversized", strings.Repeat("a", 129)),
		LifecycleValue("injected", "delivery\nevent=spoof"),
		LifecycleValue("url", "https://example.test?auth=private"),
	)...)
	if logged := output.String(); !strings.HasSuffix(logged, "INFO event=build_queued component=control_plane build_id=build-1\n") || strings.Count(logged, "\n") != 1 {
		t.Fatalf("unexpected record: %q", logged)
	}
	output.Reset()
	LogExecutionLifecycle("INFO", "execution_claimed", "worker", ExecutionIdentity{JobID: "job-1", WorkerID: "host-1:42", AttemptNumber: 2}.Fields()...)
	if logged := output.String(); !strings.HasSuffix(logged, "execution_job_id=job-1 worker_id=host-1:42 step_index=0 attempt_number=2\n") {
		t.Fatalf("unexpected execution identity: %q", logged)
	}
}
