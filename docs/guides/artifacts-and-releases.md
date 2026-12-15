# From build output to release

Open the [Proof build](../getting-started.md), find `proof.txt` in **Artifacts**, and choose **Download** for those exact bytes. **Open artifact** shows the concrete output; **Repository view** takes you to its logical package. For another build's output, start at **Artifacts** in the main navigation and check the producing build and source revision before downloading.

## Find, download, and verify

In the repository view, find the package by project, job, and logical path.
Select the concrete instance behind the version or channel you want and check
the producing build, source revision, platform when present, and SHA-256.
For automation, record the build and artifact IDs for the selected instance
and use an authenticated CLI context:

```sh
coyote build artifacts "$BUILD_ID"
coyote build artifacts download "$BUILD_ID" --artifact "$ARTIFACT_ID" --output proof.txt
shasum -a 256 proof.txt
```

Compare the hash to the recorded SHA-256 before consuming the file. On systems
with GNU coreutils you can use `sha256sum proof.txt`. Prefer the artifact ID
over a name or basename that might match several instances. Record an
immutable version or the exact IDs and digest for pinned consumers; resolve a
channel again only when you intend to follow its movement.

## Keep a version; move a channel

Repeated runs of a saved job can publish different instances at the same logical path. For a saved job, the job and logical path identify the package. Use **Assign version** on an instance to give that output an immutable version: the version cannot later identify another file. A package channel, by contrast, can point to today's tested instance and move to a newer one later. Use an immutable version when reproducibility matters and a channel when consumers should follow a moving choice.

To automate assignment in a saved job, use the [versioned artifact example](../reference/pipeline.md#versioned-artifact-example). Declared artifacts can inherit the build's resolved application version; an artifact-local template overrides it and inheritance can be disabled. After verifying the intended instance, use **Assign channel** on its detail page to move a package channel. Assigning a version alone does not move a channel. If automatic assignment reports a conflict, check which instance the version already identifies; rebuilding the same source does not transfer an immutable version.

## Start a consumer when an artifact is published

Configure an enabled consumer job in the **same project** with an artifact
trigger for the saved producer job and exact, case-sensitive logical path, such
as `proof.txt`. Use the stored path, not a glob, display name, version, or
channel. Run the producer, open its build, and inspect the trigger delivery
and downstream build. A match is recorded with committed artifact metadata,
not on blob upload, version assignment, or channel movement.

Delivery waits until the producer build is terminal and is processed
asynchronously. Failure and cancellation also release the delivery gate for
artifacts that were already published; they do not create a delivery for
missing outputs. Inspect the producer result rather than assuming success.
Self-triggers, artifact-trigger chains, and historical backfill are excluded.
Trigger edits apply to future publications, not deliveries already recorded.

The consumer uses its current pipeline. On a backend configured for artifact
handoff, Coyote stages the file at
`.coyote/trigger-artifacts/$COYOTE_TRIGGER_ARTIFACT_PATH` relative to the
consumer's workspace root. For a command starting there, read it with
`cat ".coyote/trigger-artifacts/$COYOTE_TRIGGER_ARTIFACT_PATH"`.
`COYOTE_TRIGGER_ARTIFACT_ID` identifies the exact instance. The consumer does
not share the producer's workspace or need to fetch a moving channel. Inspect
the delivery or build preparation logs if the consumer does not start or the
handoff fails.

## Coordinate several outputs

Start with the [artifact-only release](../reference/pipeline.md#artifact-only-release-example)
in a saved job with collection enabled. For an output image, the
[artifact input example](../reference/pipeline.md#image-build-with-an-artifact-input-example)
shows how to stage a direct dependency's file into a Docker context. The
[combined release](../reference/pipeline.md#artifact-and-image-release-example)
uses the same Dockerfile and requires the documented Cloud Build setup.

Inspect **Application release** on the build. Verify the version, artifact
instances, and image digest references. Use the digest, such as
`REGISTRY/REPOSITORY/IMAGE@sha256:DIGEST`, to pin a container consumer. Do not
promote or consume the set as a release until it is complete. If a publication
is partial, inspect individual outputs before rerunning; some immutable
versions or image tags may already be spoken for. After validation, promote
the complete release with `coyote release promote "$RELEASE_ID" --channel stable`.

| Which pointer? | What it selects |
| --- | --- |
| Package channel | A concrete artifact instance within one package. |
| Application-release channel | A complete coordinated output set within a job-backed application stream. `latest` can advance on completion when configured; `stable` is a deliberate promotion. |
| Coyote product release manifest | Coyote's own distribution, including component images, CLI and chart. Application completion does not publish this manifest or advance a product channel. See [Coyote software releases](../releases.md). |
