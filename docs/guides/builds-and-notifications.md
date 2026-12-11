# Builds and notifications

Open **Activity > Builds** and select a build by job, number and source ref. **Queue** shows work waiting for capacity; **Workers** shows worker availability. A queue entry is not evidence that a command has started. On the build page check the execution status, attempt and revision before interpreting the log.

## Investigate a failure

1. Use **View step logs** on the failed-step summary to open the affected step in **Execution**. The summary distinguishes confirmed command failures from infrastructure problems. A helper exit code is not a command exit code. For a queued build with no output, inspect Queue and Workers first.
2. Check **Details**, **Outputs**, the build's artifacts and **Provenance**. Compare the source commit and execution image with a successful build. Treat logs as potentially sensitive even when redaction is enabled.
3. Use **Rerun** for another attempt when appropriate. For a code fix, push the change and run the saved job on the corrected ref. Keep the failed build ID when sharing an investigation; a later success is a different result.

A workspace preparation failure can confirm the command did not start. A Kubernetes execution deadline, eviction, or Docker runtime failure may leave the command outcome unknown. A numeric exit of `124` alone does not establish a timeout. Nonfatal cache warnings appear in the step's **Details** and do not change the build result.

In Kubernetes, the command timeout wrapper exits `124` when it enforces its deadline, but also forwards a command's own exit `124`. Both look the same to the controller. Wrapper text is not trusted evidence because the build can write the same output. Without a trusted signal separating those outcomes, a wrapper timeout may appear as an unattributed execution failure. The Kubernetes Job's `DeadlineExceeded` condition still reports an execution timeout, and failure of the timeout-tool init container proves the command did not start.

For example, the [first build](../getting-started.md) logs `coyote-compose-ok` and lists one collected artifact. An exit code of zero alone doesn't prove the expected file was collected: check its name, size and download. For scripts, [inspect the same results with the CLI](agent-workflows.md).

## Choose who gets notified

On an authenticated instance, use personal notification settings (`/settings/my-notifications`) to opt into commit-author success or failure events. Choose a delivery method your administrator has configured. For personal Slack DMs, first link your Slack identity in the connected workspace, then enable Slack for the desired events. Linking alone does not subscribe you.

Administrators manage shared delivery configuration under `/settings/notifications`. Email delivery needs a working SMTP sender. Connecting a Slack workspace does not create project or job channel routing. See the [Slack setup and identity guide](../slack-workspace-integration.md) and the [local Mailpit check](../contributing/local-development.md#notification-and-fixture-checks).
