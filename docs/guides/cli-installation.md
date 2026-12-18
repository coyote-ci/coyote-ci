# Install and configure the Coyote CLI

You do not need an existing `coyote` binary or administrator access to install the CLI. Ask your instance operator for the server base URL and exact Coyote release version first. The CLI is separate from the [server installation](../getting-started.md#open-coyote).

## Select a release and platform

Start with the exact-version manifest linked from the [project's published release instructions](../../README.md#try-coyote-on-one-host), or ask your operator for the manifest for your deployment. If you have the operator's release-store location, the manifest is `releases/<version>.json` under that directory or GCS prefix. A private store may require separate storage access; ask for a trusted copy if you don't have access. Verify that the manifest's `release` matches the version you intend to install. If you start from a `latest` or `stable` pointer, record its exact release and verify the SHA-256 of the manifest bytes against the pointer's `manifest_digest` from your trusted release source. Don't use a mutable channel as an unattended install pin.

Use the [V3 release manifest](../releases.md#v3-application-release-manifest) entry in `cli_artifacts` for your operating system and CPU. `amd64` means x86-64 (Intel or AMD); `arm64` means AArch64 (including Apple silicon). Pick the native architecture, not the architecture reported by an emulated shell.

| System | Manifest key | Archive | Executable at archive root |
| --- | --- | --- | --- |
| macOS Intel | `darwin-amd64` | `coyote_darwin_amd64.tar.gz` | `coyote` |
| macOS Apple silicon | `darwin-arm64` | `coyote_darwin_arm64.tar.gz` | `coyote` |
| Linux x86-64 | `linux-amd64` | `coyote_linux_amd64.tar.gz` | `coyote` |
| Linux AArch64 | `linux-arm64` | `coyote_linux_arm64.tar.gz` | `coyote` |
| Windows x64 | `windows-amd64` | `coyote_windows_amd64.zip` | `coyote.exe` |
| Windows Arm64 | `windows-arm64` | `coyote_windows_arm64.zip` | `coyote.exe` |

The GoReleaser filenames do not include a version; keep the manifest and archive together in a fresh directory for this install. The packaging job generates a separate `checksums.txt`; use the per-archive SHA-256 in the trusted manifest for the procedure below. If the manifest has no CLI entry for your platform, do not invent an archive URL. Request a verified archive from the operator or use the pinned-source fallback below.

## Obtain the manifest and archive

1. Download the trusted exact-version manifest with your browser or an HTTPS client and name the local copy `manifest.json`. If your release instructions provide a manifest SHA-256, compare it with the original downloaded bytes before using any entries. Use `shasum -a 256 manifest.json` (or `sha256sum manifest.json` on Linux), or `(Get-FileHash -Algorithm SHA256 -LiteralPath .\manifest.json).Hash` in PowerShell. A channel pointer includes a `sha256:` prefix; compare its hexadecimal portion.
2. Inspect `cli_artifacts[platform]`: `url` is the download URL, `filename` is the archive name, `size` is the expected byte count, `sha256` is the digest of the **archive bytes**, and `build_id` identifies the producing Coyote build. In current one-build publications, that ID matches `assembly.build_id`; `assembly.source.commit` gives the pinned source revision. If those IDs differ, get the producing build's provenance from the publisher rather than assuming it used the assembly commit.
3. Use the access method appropriate to the recorded URL. Save the original archive with its manifest `filename`, without unpacking or repacking it:
   - **Public archive:** When public GCS publication was explicitly enabled and read access configured, download from the manifest's HTTPS URL with no Coyote credentials, for example `curl --fail --silent --show-error --proto '=https' --output "$ARCHIVE_FILENAME" "$ARCHIVE_URL"` after setting both variables from the reviewed entry. The [release reference](../releases.md#one-build-one-publication) documents the special `0.0.34` mirror and its manifest digest. Do not extrapolate its URL to other versions.
   - **Authenticated archive:** Otherwise, the URL normally points to an artifact on the publishing instance. Sign in to that instance and download the archive from its producing build in the browser, or use an HTTPS client with a human PAT scoped to `artifact:read` and viewer access to that project. The publishing instance may not be the one you plan to use. If you lack access, ask for a verified copy; do not request admin access or send a token for one host to another.

The size and SHA-256 checks below establish that the download matches the **trusted manifest**. They are not independent signature verification: someone able to replace both files could supply a matching hash. Build IDs and commits are provenance recorded by the publisher, not signatures. Use the manifest from an independently trusted release or operator channel; do not accept a replacement manifest just because a download fails verification.

## Verify and install the archive

Run the block for your platform from the directory containing `manifest.json` and the downloaded archive. Set the exact version and platform key for your install; `0.0.35` is an example pin, not a recommendation to install that version. Do not run any extracted file if any check fails.

### macOS and Linux

Use Bash, `jq`, `tar`, and either `shasum` or `sha256sum`. This extracts only the root executable to a temporary file, then installs it into a user-owned directory.

```bash
(
  set -euo pipefail
  version=0.0.35
  platform=darwin-arm64
  case "$platform" in darwin-amd64|darwin-arm64|linux-amd64|linux-arm64) ;; *) exit 1 ;; esac
  archive="coyote_${platform/-/_}.tar.gz"
  entry=$(jq -ce --arg version "$version" --arg platform "$platform" --arg archive "$archive" '
    select(.schema_version == 3 and .release == $version) | .cli_artifacts[$platform]
    | select(.filename == $archive and (.size | type == "number" and . > 0 and floor == .)
        and (.sha256 | test("^[0-9a-f]{64}$")))' manifest.json) || { echo 'No matching verified archive metadata' >&2; exit 1; }
      test "$(wc -c < "$archive" | tr -d '[:space:]')" = "$(jq -r '.size' <<< "$entry")" || { echo 'Archive size mismatch' >&2; exit 1; }
  if command -v shasum >/dev/null 2>&1; then
    digest=$(shasum -a 256 "$archive")
  else
    digest=$(sha256sum "$archive")
  fi
  test "${digest%% *}" = "$(jq -r '.sha256' <<< "$entry")" || { echo 'Archive SHA-256 mismatch' >&2; exit 1; }
  staging=$(mktemp -d)
  trap 'rm -rf -- "$staging"' EXIT
  tar -xOzf "$archive" coyote > "$staging/coyote"
  mkdir -p "$HOME/.local/bin"
  install -m 0755 "$staging/coyote" "$HOME/.local/bin/coyote"
  "$HOME/.local/bin/coyote" version --json
)
```

Compare `.cli.version` with `release` and `.cli.commit` with the producing source commit. To use the short command, add `$HOME/.local/bin` to your shell's `PATH` (for this shell: `export PATH="$HOME/.local/bin:$PATH"`). Run `command -v coyote` to check that you aren't picking up an older copy.

### Windows

Use PowerShell with .NET ZIP support. Install only the root `coyote.exe`, using a fixed user-owned destination instead of extracting every archive path. The destination must not already contain `coyote.exe`; use a fresh directory or move an older copy out of the way first.

```powershell
$ErrorActionPreference = 'Stop'
$Version = '0.0.35'
$Platform = 'windows-arm64'
if ($Platform -notin @('windows-amd64', 'windows-arm64')) { throw 'Choose a Windows platform key' }
$Manifest = Get-Content -Raw -LiteralPath .\manifest.json -ErrorAction Stop | ConvertFrom-Json -ErrorAction Stop
if ($Manifest.schema_version -ne 3 -or $Manifest.release -cne $Version) { throw 'Wrong manifest version' }
$Archive = 'coyote_' + $Platform.Replace('-', '_') + '.zip'
$Entry = $Manifest.cli_artifacts.$Platform
if ($Entry.filename -cne $Archive -or $Entry.size -le 0 -or $Entry.sha256 -cnotmatch '^[0-9a-f]{64}$') {
    throw 'Invalid archive metadata'
}
$File = Get-Item -LiteralPath $Archive -ErrorAction Stop
if ($File.Length -ne $Entry.size) { throw 'Archive size mismatch' }
if ((Get-FileHash -Algorithm SHA256 -LiteralPath $File.FullName -ErrorAction Stop).Hash -ine $Entry.sha256) {
    throw 'Archive SHA-256 mismatch'
}
Add-Type -AssemblyName System.IO.Compression.FileSystem -ErrorAction Stop
$Bin = Join-Path $HOME '.coyote-bin'
New-Item -ItemType Directory -Path $Bin -Force -ErrorAction Stop | Out-Null
$Exe = Join-Path $Bin 'coyote.exe'
$Zip = [IO.Compression.ZipFile]::OpenRead($File.FullName)
try {
    $Member = $Zip.GetEntry('coyote.exe')
    if ($null -eq $Member) { throw 'Missing root coyote.exe' }
    [IO.Compression.ZipFileExtensions]::ExtractToFile($Member, $Exe, $false)
} finally {
    $Zip.Dispose()
}
& $Exe version --json
if ($LASTEXITCODE -ne 0) { throw 'CLI version check failed' }
```

Compare `.cli.version` and `.cli.commit` with the manifest as above. Add `$Bin` to your user `Path` for future sessions; for this session use `$env:Path = "$Bin;$env:Path"`. Check the resolved command with `Get-Command coyote`.

## Build from a trusted source revision

If no verified archive is available, use the official source repository at the **full producing commit** from the trusted manifest, or an exact commit independently approved by your operator. This is a local build, not the publisher's binary; its checksum need not match the published archive. Before building, check `backend/go.mod` at that revision for the required Go version (the current branch declares Go 1.27.5). You need Git, that Go toolchain, and access to the Go module dependencies or a populated module cache. No Docker, C compiler or existing CLI is needed for this CGO-disabled build.

Run in Bash on macOS/Linux, or in Git Bash with native Git and Go on Windows. Set `SOURCE_COMMIT` to the trusted full revision before running; use a fresh checkout directory. The explicit `source` label avoids presenting a local build as an official release.

```bash
(
  set -euo pipefail
  : "${SOURCE_COMMIT:?Set SOURCE_COMMIT to the trusted full commit}"
  git clone https://github.com/coyote-ci/coyote-ci.git coyote-cli-source
  cd coyote-cli-source
  git checkout --detach "$SOURCE_COMMIT"
  test "$(git rev-parse HEAD)" = "$SOURCE_COMMIT"
  cd backend
  unset GOOS GOARCH
  exe=./tmp/coyote
  if [ "$(go env GOOS)" = windows ]; then exe="$exe.exe"; fi
  package=github.com/coyote-ci/coyote-ci/backend/internal/versioninfo
  CGO_ENABLED=0 GOWORK=off go build -trimpath \
    -ldflags "-X $package.Version=source -X $package.Commit=$SOURCE_COMMIT" \
    -o "$exe" ./cmd/coyote
  "$exe" version --json
)
```

Expect `.cli.version` to be `source` and `.cli.commit` to be the requested full SHA. The executable is at `coyote-cli-source/backend/tmp/coyote` (`coyote.exe` on Windows); install it in your user-owned binary directory as above. Check your shell's resolved path after installation.

## Configure the instance and credentials

Connect to an [authenticated installation](authentication.md). Have an operator [provision your human identity and project access](identity-administration.md#provision-and-grant-access-to-humans), then create a scoped personal token. Use the [credential lifecycle guide](identity-administration.md#issue-rotate-and-revoke-credentials) when rotating or revoking it.

Use the instance base URL, without a trailing `/api`. Use HTTPS for authenticated deployments. Plain HTTP is appropriate only for the loopback evaluation instance with identity disabled; do not send a token there. Replace the example hostname with your trusted instance.

```sh
coyote context add work --server https://coyote.example.com --default-output human
coyote context use work
coyote context current
coyote server info --json
```

Use `--default-output json` for a JSON context, or `--json` on individual commands. For commands using a context's output default, `--json` takes precedence over `--output human|json`, then the context default; otherwise the default is human. Context metadata, including a credential **reference**, is saved under the OS user configuration directory as `coyote/config.json`. It does not contain the raw token.

On an authenticated instance, create a [human personal access token (PAT)](../../backend/docs/api-tokens.md) from your signed-in account. Use `project:read` with viewer access to discover projects and jobs; add only the scopes the workflow needs. For example, use `build:read` for status, and add `build:run` only if you must start or replay a saved job and have maintainer access. Set a short expiration and revoke the old token after verifying a replacement. No admin identity is needed for this workflow.

For a desktop context, leave `COYOTE_TOKEN` unset and run `coyote auth token set` to enter the secret at the prompt. `coyote auth token set --stdin` accepts input from a trusted secret provider without putting the secret in arguments. Both store it in the OS keyring for the selected context; a missing or locked keyring (common in headless environments) is not a reason to store it in plaintext. Verify the selected identity with `coyote auth status --json`.

For unattended use, inject `COYOTE_TOKEN` as a process environment secret, and set `COYOTE_SERVER` to the intended base URL, or `COYOTE_CONTEXT` to a preconfigured context. Do not put the literal token in a shell command, repository file, prompt, or trace. The secret never needs to appear in an argument. Keep the token and trusted server URL paired; do not share the process environment with untrusted code.

| Setting | Highest to lowest precedence |
| --- | --- |
| Context | `--context`, then `COYOTE_CONTEXT`, then saved selection |
| Server URL | `--server`, then `COYOTE_SERVER`, then selected context URL |
| Credential | `COYOTE_TOKEN`, then selected context's keyring credential |

Changing only the server URL does **not** clear the selected context's credential or `COYOTE_TOKEN`. Use a separate context for each server and a clean, explicitly scoped process environment for automation. Confirm the target before injecting a secret.

[Service-account credentials](../../backend/docs/service-account-credentials.md) are not a drop-in replacement for PATs. Where enabled, they allow six specific known-ID REST reads with an exact project viewer grant, including a scoped artifact download. They do not support CLI `auth status`, project/job discovery, build submission, logs, or MCP. Use the documented REST download directly if the operator has already granted an eligible consumer that access.

## Check CLI and server compatibility

Run `coyote version --json` for local `.cli.version` and `.cli.commit`, and `coyote server info --json` for remote `.server.version`, `.server.commit`, `.server.api_version`, and `.server.capabilities`. Check `.server_url` as well. Choose the exact product release matching the deployment when available; for a pinned-source build compare commits rather than release strings. Server info requires no PAT scope; a locally evaluated unauthenticated server does not need a token at all.

These commands report metadata, not a compatibility guarantee or negotiation. If versions differ or metadata is unavailable, ask the operator for the matching release or a supported pair. Check the capability needed by your workflow and try a permitted read before a mutation (for example `coyote project list --json` with `project:read`). A missing scope or project grant is not evidence of a version mismatch. See [run a saved job from an agent](agent-workflows.md) for the next step.