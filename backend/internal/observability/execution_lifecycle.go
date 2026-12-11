package observability

import (
	"log"
	"strconv"
	"strings"
)

type LifecycleField struct {
	name  string
	value string
}

type ExecutionIdentity struct {
	BuildID       string
	StepID        string
	JobID         string
	WorkerID      string
	ExecutionKind string
	StepIndex     int
	AttemptNumber int
}

func (identity ExecutionIdentity) Fields() []LifecycleField {
	fields := []LifecycleField{
		LifecycleValue("build_id", identity.BuildID),
		LifecycleValue("step_id", identity.StepID),
		LifecycleValue("execution_job_id", identity.JobID),
		LifecycleValue("worker_id", identity.WorkerID),
		LifecycleValue("execution_kind", identity.ExecutionKind),
	}
	if (identity.StepID != "" || identity.JobID != "") && identity.StepIndex >= 0 {
		fields = append(fields, LifecycleNumber("step_index", int64(identity.StepIndex)))
	}
	if identity.AttemptNumber > 0 {
		fields = append(fields, LifecycleNumber("attempt_number", int64(identity.AttemptNumber)))
	}
	return fields
}

func LifecycleValue(name, value string) LifecycleField {
	if len(value) == 0 || len(value) > 128 {
		return LifecycleField{}
	}
	for _, char := range value {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9', strings.ContainsRune("-_.:", char):
		default:
			return LifecycleField{}
		}
	}
	return LifecycleField{name: name, value: value}
}

func LifecycleNumber(name string, value int64) LifecycleField {
	return LifecycleField{name: name, value: strconv.FormatInt(value, 10)}
}

func LogExecutionLifecycle(level, event, component string, fields ...LifecycleField) {
	parts := []string{level, "event=" + event, "component=" + component}
	for _, field := range fields {
		if field.name != "" {
			parts = append(parts, field.name+"="+field.value)
		}
	}
	log.Print(strings.Join(parts, " "))
}
