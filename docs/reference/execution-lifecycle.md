# Execution lifecycle logs

Coyote emits single-line lifecycle records to the control-plane, worker, Kubernetes-controller, and trusted-helper process logs. Records use `event=`, `component=`, and flat `key=value` fields. These are operational logs, not build output, a durable audit trail, or a completeness guarantee across restarts or mixed-version rollouts.

## Join keys

| Field | Meaning and lifetime |
| --- | --- |
| `build_id` | One build run. A rerun or explicit job retry gets a new build ID. |
| `step_id`, `step_index` | The persisted step and its zero-based position within the build. Index alone is not a join key. |
| `execution_job_id`, `attempt_number` | The durable attempt row and its ordinal. A new owner reclaiming the same row keeps both values. |
| `worker_id`, `execution_kind` | Current owner as observed by that component and the resolved execution kind, when known. A worker ID does not identify a lease. |
| `rerun_of_build_id`, `retry_of_job_id`, `lineage_root_job_id` | Links from a new rerun or explicit retry to the source build, previous attempt, and first attempt as applicable. They are not emitted as new lineage on lease reclaim. |
| `k8s_namespace`, `k8s_job_name`, `k8s_job_uid`, `k8s_pod_name`, `k8s_pod_uid` | Workload identity when observed or verified. The deterministic Job name can outlive an object; compare UIDs to distinguish replacements. |
| `helper_role`, `operation` | The helper's scoped role and operation. Join helper records on `execution_job_id` and `k8s_pod_uid`, then narrow by role and time. There is no per-request ID shared by client and server. |

Fields that are missing, unavailable, unsafe to render, or not yet verified are omitted. Control-plane helper records never use an unverified request's job ID or Pod UID as authoritative. Claim tokens, launch digests, credentials, URLs, request bodies, raw error strings, environment values, and command output are not lifecycle fields.

## Events

- **Admission:** `build_created` reports manual persistence before any separate planning. `build_queued` reports a committed manual plan, a successful webhook fan-out member, a new artifact-triggered build, or a rerun. Use `trigger_kind`, `provider` and `delivery_id`, or `artifact_trigger_delivery_id` and `producer_build_id` to follow the source. GitHub's delivery outcome still reports the ledger result independently; some builds may have committed even if fan-out or ledger finalization failed. `execution_retry_queued` identifies an explicit retry and its lineage. `execution_plan_failed` indicates a failed planning write or plan construction.
- **Execution:** `execution_claimed` reports a durable ownership claim. `execution_started` reports local dispatch or observed Kubernetes build-container start. `execution_result_observed` reports a runner return or verified build-container termination, not a database write. `execution_completed` is emitted only for an accepted, claim-fenced completion and can have a failed workload outcome. `execution_completion_rejected` reports a stale claim or invalid transition. Claim, runner, execution, and side-effect failures use separate events and bounded reasons.
- **Kubernetes:** `k8s_workload_created` reports a successful creation; `k8s_workload_attached` reports the first observation during a claim, including attachment to an existing Job after restart. `k8s_workload_replaced` includes `previous_k8s_job_uid` when a different UID is observed for that claim. `k8s_pod_observed` reports a Pod owned by that Job. Repeated polls of the same workload do not repeat attachment, start, or result records.
- **Helpers:** `helper_operation_finished` on `trusted_helper` summarizes the command or capability exchange with `outcome`, `duration_ms`, `http_retries`, and `ownership_retries`. The `control_plane` counterpart summarizes each HTTP request with `http_status`, `outcome`, and `duration_ms`. A successful server request is not proof of client receipt. A degraded best-effort operation does not imply the build failed.

## Follow a build into its helpers

Start with `coyote build status "$build_id"`; `coyote build logs "$build_id"` shows build output separately. Filter collected control-plane and worker/controller logs by the build ID to find the execution-job ID, then filter all process logs by that job ID. Use exact field matches or a trailing whitespace/end-of-line boundary when searching text.

```sh
kubectl get jobs,pods -n "$namespace" -l "coyote-ci.io/build-id=$build_id"
kubectl get pod -n "$namespace" "$pod" -o jsonpath='{.metadata.uid}'
kubectl logs -n "$namespace" "$pod" -c "$helper_container" | grep -F "execution_job_id=$execution_job_id "
```

Compare the Pod UID with `k8s_pod_uid` in the helper summary and authorized server operation. For example, an investigation might show these records (unrelated fields omitted):

```text
INFO event=build_queued component=control_plane build_id=b1 trigger_kind=webhook provider=github delivery_id=d1
INFO event=execution_claimed component=worker build_id=b1 step_id=s1 execution_job_id=j1 worker_id=w1 step_index=0 attempt_number=1
INFO event=k8s_pod_observed component=kubernetes_controller build_id=b1 execution_job_id=j1 k8s_job_uid=ku1 k8s_pod_uid=pu1
INFO event=helper_operation_finished component=control_plane build_id=b1 execution_job_id=j1 k8s_pod_uid=pu1 helper_role=prepare operation=workspace_prepare http_status=200 outcome=success
INFO event=helper_operation_finished component=trusted_helper execution_job_id=j1 k8s_pod_uid=pu1 helper_role=prepare operation=workspace_prepare outcome=recovered http_retries=1 ownership_retries=0
INFO event=execution_result_observed component=kubernetes_controller build_id=b1 execution_job_id=j1 k8s_pod_uid=pu1 exit_code=0
INFO event=execution_completed component=worker build_id=b1 execution_job_id=j1 outcome=success exit_code=0
```