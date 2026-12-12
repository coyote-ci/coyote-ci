package observability

import "context"

type workspaceHelperLogKey struct{}

type WorkspaceHelperOperation struct {
	Fields  []LifecycleField
	Outcome string
	Reason  string
}

func ObserveWorkspaceHelper(ctx context.Context) (context.Context, *WorkspaceHelperOperation) {
	operation := &WorkspaceHelperOperation{}
	return context.WithValue(ctx, workspaceHelperLogKey{}, operation), operation
}

func RecordVerifiedHelper(ctx context.Context, identity ExecutionIdentity, role, podUID, podName, jobUID, namespace string) {
	if operation, ok := ctx.Value(workspaceHelperLogKey{}).(*WorkspaceHelperOperation); ok {
		operation.Fields = append(identity.Fields(), LifecycleValue("helper_role", role), LifecycleValue("k8s_pod_uid", podUID),
			LifecycleValue("k8s_pod_name", podName), LifecycleValue("k8s_job_uid", jobUID), LifecycleValue("k8s_namespace", namespace))
	}
}
