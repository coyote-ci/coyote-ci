package pipeline

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/testutil/docexamples"
	"github.com/coyote-ci/coyote-ci/backend/internal/versioning"
)

func TestParse_ValidMinimal(t *testing.T) {
	yaml := `
version: 1
steps:
  - name: Lint
    run: golangci-lint run
artifacts:
  - dist/**
  - reports/*.xml
`
	pf, err := Parse([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if pf.Version != 1 {
		t.Errorf("expected version 1, got %d", pf.Version)
	}
	if len(pf.Steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(pf.Steps))
	}
	if pf.Steps[0].Name != "Lint" {
		t.Errorf("expected step name Lint, got %q", pf.Steps[0].Name)
	}
	if pf.Steps[0].Run != "golangci-lint run" {
		t.Errorf("expected run 'golangci-lint run', got %q", pf.Steps[0].Run)
	}
}

func TestLoadAndResolve_RepositoryPipeline(t *testing.T) {
	data, readErr := os.ReadFile(filepath.Join("..", "..", "..", ".coyote", "pipeline.yml"))
	if readErr != nil {
		t.Fatalf("read repository pipeline: %v", readErr)
	}
	resolved, loadErr := LoadAndResolve(data)
	if loadErr != nil {
		t.Fatalf("load repository pipeline: %v", loadErr)
	}
	if resolved.Cache != nil {
		t.Fatalf("pipeline cache=%#v, want nil", resolved.Cache)
	}

	byName := make(map[string]ResolvedStep, len(resolved.Steps))
	for _, step := range resolved.Steps {
		byName[step.Name] = step
	}
	wantDependencies := map[string][]string{
		"Backend Format Check":  nil,
		"Backend Dependencies":  nil,
		"Frontend Install":      nil,
		"Backend Vet":           {"node-001"},
		"Backend Test":          {"node-001"},
		"Frontend Test":         {"node-002"},
		"Coyote Server Image":   {"node-000", "node-003", "node-004"},
		"Coyote Frontend Image": {"node-005"},
		"Coyote Worker Image":   {"node-000", "node-003", "node-004"},
		"CLI Packages":          {"node-000", "node-003", "node-004"},
		"Coyote MCP Image":      {"node-000", "node-003", "node-004"},
		"Coyote Migrate Image":  {"node-000", "node-003", "node-004"},
		"Release Schema Target": {"node-004"},
		"Helm Package":          {"node-000"},
	}
	if len(resolved.Steps) != len(wantDependencies) {
		t.Fatalf("resolved %d steps, want %d", len(resolved.Steps), len(wantDependencies))
	}
	for offset, name := range []string{"Coyote Server Image", "Coyote Frontend Image", "Coyote Worker Image", "CLI Packages", "Coyote MCP Image", "Coyote Migrate Image"} {
		if got := resolved.Steps[6+offset].Name; got != name {
			t.Fatalf("claim order at index %d: got %q, want %q", 6+offset, got, name)
		}
	}
	for name, want := range wantDependencies {
		step, found := byName[name]
		if !found {
			t.Fatalf("resolved pipeline missing %q", name)
		}
		if strings.Join(step.DependsOnNodeIDs, ",") != strings.Join(want, ",") {
			t.Fatalf("step %q dependencies=%#v, want %#v", name, step.DependsOnNodeIDs, want)
		}
	}
	wantImageTimeouts := map[string]int{
		"Coyote Server Image":   1200,
		"Coyote Frontend Image": 600,
		"Coyote Worker Image":   1200,
		"Coyote MCP Image":      900,
		"Coyote Migrate Image":  900,
	}
	for name, want := range wantImageTimeouts {
		if got := byName[name].TimeoutSeconds; got != want {
			t.Fatalf("step %q timeout=%d, want %d", name, got, want)
		}
	}
	for _, name := range []string{"Backend Format Check", "Backend Dependencies", "Backend Vet", "Backend Test"} {
		if byName[name].Cache == nil || byName[name].Cache.Preset != "go" {
			t.Fatalf("step %q cache=%#v, want Go preset", name, byName[name].Cache)
		}
	}
	for _, name := range []string{"Frontend Install", "Frontend Test"} {
		if byName[name].Cache == nil || byName[name].Cache.Preset != "node" {
			t.Fatalf("step %q cache=%#v, want Node preset", name, byName[name].Cache)
		}
	}
	dependenciesCache := byName["Backend Dependencies"].Cache
	if dependenciesCache.ComponentPolicies["go-module"] != "pull-push" || dependenciesCache.ComponentPolicies["go-build"] != "off" {
		t.Fatalf("unexpected dependency cache policy: %+v", dependenciesCache)
	}
	serverImage := byName["Coyote Server Image"]
	if len(resolved.Release.Images) != 5 || len(resolved.Release.Artifacts) != 10 {
		t.Fatalf("release outputs: %+v", resolved.Release)
	}
	for _, name := range resolved.Release.Images {
		if strings.Join(byName[name].RemoteImageBuild.Platforms, ",") != "linux/amd64,linux/arm64" {
			t.Fatalf("missing release platforms for %s", name)
		}
	}
	for _, name := range resolved.Release.Artifacts {
		producers := 0
		for _, step := range resolved.Steps {
			for _, declaration := range step.ArtifactDecls {
				if declaration.Name == name {
					producers++
				}
			}
		}
		if producers != 1 {
			t.Fatalf("release artifact %s has %d producing steps", name, producers)
		}
	}
	if len(serverImage.RemoteImageBuild.ArtifactInputs) != 0 {
		t.Fatalf("Coyote Server Image artifact inputs=%#v, want none", serverImage.RemoteImageBuild.ArtifactInputs)
	}
	if _, found := byName["List Image Artifacts"]; found {
		t.Fatal("repository pipeline retains redundant List Image Artifacts step")
	}
}

func TestRepositoryCLIPackaging(t *testing.T) {
	data, readErr := os.ReadFile(filepath.Join("..", "..", "..", ".coyote", "pipeline.yml"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	parsed, parseErr := Parse(data)
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	var packaging StepDef
	for _, step := range parsed.Steps {
		if step.Name == "CLI Packages" {
			packaging = step
		}
	}
	if packaging.Run == "" || len(packaging.Artifacts.Declarations) != 8 || packaging.TimeoutSeconds == nil || *packaging.TimeoutSeconds != 1800 {
		t.Fatal("CLI packaging must retain its eight outputs and timeout")
	}
	if packaging.Cache == nil || packaging.Cache.Preset != "go" || packaging.Cache.Policy != "off" {
		t.Fatal("CLI packaging must retain cache mounts without restoring or saving unrelated build objects")
	}
	for _, test := range []struct {
		name string
		arch string
		fail string
	}{
		{name: "amd64", arch: "x86_64"},
		{name: "arm64", arch: "aarch64"},
		{name: "arm64 alias", arch: "arm64"},
		{name: "unsupported", arch: "s390x", fail: "architecture"},
		{name: "download failure", arch: "x86_64", fail: "download"},
		{name: "checksum failure", arch: "x86_64", fail: "checksum"},
		{name: "extraction failure", arch: "x86_64", fail: "extract"},
		{name: "build failure", arch: "x86_64", fail: "build"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{"bin", "tmp"} {
				if mkdirErr := os.Mkdir(filepath.Join(root, dir), 0o755); mkdirErr != nil {
					t.Fatal(mkdirErr)
				}
			}
			for name, script := range map[string]string{
				"uname": `printf '%s\n' "$HOST_ARCH"`,
				"curl": `test "$6" = "https://github.com/goreleaser/goreleaser/releases/download/v2.12.7/goreleaser_Linux_${EXPECTED_ARCH}.tar.gz"
test "$FAIL_AT" != download
printf archive > "$5"`,
				"sha256sum": `test "$*" = '-c -'
read -r checksum archive
test "$checksum" = "$EXPECTED_SHA"
test -s "$archive"
test "$FAIL_AT" != checksum`,
				"tar": `test "$FAIL_AT" != extract
test "$1" = '-xzf'
test "$3" = '-C'
test "$5" = goreleaser
cp "$PACKAGING_ROOT/tool" "$4/goreleaser"`,
			} {
				if writeErr := os.WriteFile(filepath.Join(root, "bin", name), []byte("#!/bin/sh\nset -eu\n"+script+"\n"), 0o700); writeErr != nil {
					t.Fatal(writeErr)
				}
			}
			tool := `#!/bin/sh
set -eu
test "$*" = 'release --config .goreleaser.yml --snapshot --clean --skip=publish --parallelism 1'
touch "$PACKAGING_ROOT/invoked"
test "$FAIL_AT" != build
`
			if writeErr := os.WriteFile(filepath.Join(root, "tool"), []byte(tool), 0o700); writeErr != nil {
				t.Fatal(writeErr)
			}
			expectedArch := "x86_64"
			expectedSHA := "de95c5d1e728e18753c3ddcf02974d63d6432f0a7355a5afa6813971a95a01b8"
			if test.arch == "arm64" || test.arch == "aarch64" {
				expectedArch = "arm64"
				expectedSHA = "7948d8ce09cce3d3a2fff9202eae47d2223958e508f849b340345583bb2c0e1f"
			}
			command := exec.Command("sh", "-c", packaging.Run)
			command.Dir = root
			command.Env = append(os.Environ(), "PATH="+filepath.Join(root, "bin")+":"+os.Getenv("PATH"),
				"PACKAGING_ROOT="+root, "TMPDIR="+filepath.Join(root, "tmp"), "HOST_ARCH="+test.arch,
				"EXPECTED_ARCH="+expectedArch, "EXPECTED_SHA="+expectedSHA, "FAIL_AT="+test.fail)
			output, runErr := command.CombinedOutput()
			if (runErr == nil) != (test.fail == "") {
				t.Fatalf("packaging error=%v, output=%s", runErr, output)
			}
			_, statErr := os.Stat(filepath.Join(root, "invoked"))
			wantInvoked := test.fail == "" || test.fail == "build"
			if (statErr == nil) != wantInvoked {
				t.Fatalf("tool invocation=%v, want %v", statErr == nil, wantInvoked)
			}
			entries, entriesErr := os.ReadDir(filepath.Join(root, "tmp"))
			if entriesErr != nil || len(entries) != 0 {
				t.Fatalf("temporary tool files were not cleaned: %v, %v", entries, entriesErr)
			}
		})
	}
}

func TestRepositorySchemaTargetPackaging(t *testing.T) {
	data, readErr := os.ReadFile(filepath.Join("..", "..", "..", ".coyote", "pipeline.yml"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	parsed, parseErr := Parse(data)
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	var packaging StepDef
	for _, step := range parsed.Steps {
		if step.Name == "Release Schema Target" {
			packaging = step
		}
	}
	if packaging.Run == "" {
		t.Fatal("missing schema target packaging command")
	}
	t.Run("new Goose migration", func(t *testing.T) {
		root := t.TempDir()
		module, pathErr := filepath.Abs(filepath.Join("..", ".."))
		if pathErr != nil {
			t.Fatal(pathErr)
		}
		build := exec.Command("go", "build", "-o", filepath.Join(root, "migrate"), "./cmd/migrate")
		build.Dir = module
		if output, buildErr := build.CombinedOutput(); buildErr != nil {
			t.Fatalf("build migrator: %v: %s", buildErr, output)
		}
		migrations := filepath.Join(root, "backend", "db", "migrations")
		if mkdirErr := os.MkdirAll(migrations, 0o755); mkdirErr != nil {
			t.Fatal(mkdirErr)
		}
		shim := "#!/bin/sh\ntest \"$*\" = 'run ./cmd/migrate -dir=db/migrations target' || exit 2\nexec ../migrate -dir=db/migrations target\n"
		if writeErr := os.WriteFile(filepath.Join(root, "go"), []byte(shim), 0o700); writeErr != nil {
			t.Fatal(writeErr)
		}
		for _, version := range []string{"79", "80"} {
			if writeErr := os.WriteFile(filepath.Join(migrations, "000"+version+"_fixture.sql"), []byte("-- +goose Up\nSELECT 1;\n"), 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
			command := exec.Command("sh", "-c", packaging.Run)
			command.Dir = root
			command.Env = append(os.Environ(), "PATH="+root+":"+os.Getenv("PATH"), "MIGRATION_SCHEMA_TARGET=", "MIGRATION_GUARD_UPGRADE=false", "DATABASE_URL=")
			if output, runErr := command.CombinedOutput(); runErr != nil {
				t.Fatalf("package target %s: %v: %s", version, runErr, output)
			}
			got, readErr := os.ReadFile(filepath.Join(root, "release", "dist", "schema-target.txt"))
			if readErr != nil || string(got) != version+"\n" {
				t.Fatalf("schema target = %q, error %v; want %s", got, readErr, version)
			}
		}
	})
	for _, test := range []struct {
		name   string
		output string
		exit   string
		valid  bool
	}{
		{name: "derived", output: "62\n", exit: "0", valid: true},
		{name: "go failure", output: "60\n", exit: "1"},
		{name: "empty", exit: "0"},
		{name: "invalid", output: "not a target\n", exit: "0"},
		{name: "zero", output: "0\n", exit: "0"},
		{name: "noncanonical", output: "057\n", exit: "0"},
		{name: "multiple lines", output: "57\n58\n", exit: "0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, pathErr := filepath.EvalSymlinks(t.TempDir())
			if pathErr != nil {
				t.Fatal(pathErr)
			}
			for _, dir := range []string{"backend", "release", "bin"} {
				if mkdirErr := os.Mkdir(filepath.Join(root, dir), 0o755); mkdirErr != nil {
					t.Fatal(mkdirErr)
				}
			}
			fakeGo := "#!/bin/sh\n" +
				"test \"$PWD\" = \"$PACKAGING_ROOT/backend\" || exit 2\n" +
				"test \"$*\" = 'run ./cmd/migrate -dir=db/migrations target' || exit 2\n" +
				"printf '%s' \"$TARGET_OUTPUT\"\nexit \"$TARGET_EXIT\"\n"
			if writeErr := os.WriteFile(filepath.Join(root, "bin", "go"), []byte(fakeGo), 0o700); writeErr != nil {
				t.Fatal(writeErr)
			}
			command := exec.Command("sh", "-c", packaging.Run)
			command.Dir = filepath.Join(root, packaging.WorkingDir)
			command.Env = append(os.Environ(), "PATH="+filepath.Join(root, "bin")+":"+os.Getenv("PATH"),
				"PACKAGING_ROOT="+root, "TARGET_OUTPUT="+test.output, "TARGET_EXIT="+test.exit, "GOWORK=off")
			output, runErr := command.CombinedOutput()
			if !test.valid {
				if runErr == nil {
					t.Fatalf("invalid target succeeded: %s", output)
				}
				for _, name := range []string{"schema-target.txt", "compatibility.json"} {
					if _, statErr := os.Stat(filepath.Join(root, "release", "dist", name)); !os.IsNotExist(statErr) {
						t.Fatalf("failed packaging produced %s: %v", name, statErr)
					}
				}
				return
			}
			if runErr != nil {
				t.Fatalf("packaging failed: %v\n%s", runErr, output)
			}
			got, artifactErr := os.ReadFile(filepath.Join(root, "release", "dist", "schema-target.txt"))
			if artifactErr != nil || string(got) != test.output {
				t.Fatalf("schema target = %q, error %v; want %q", got, artifactErr, test.output)
			}
		})
	}
}

func TestParse_FullConfig(t *testing.T) {
	yaml := strings.Join([]string{
		"version: 1",
		"pipeline:",
		"  name: backend-ci",
		"  image: golang:1.24",
		"  application_version:",
		"    template: 0.4.{build_number}",
		"env:",
		"  KEY: value",
		"steps:",
		"  - name: Lint",
		"    run: golangci-lint run",
		"    timeout_seconds: 300",
		"    working_dir: backend",
		"    env:",
		"      FOO: bar",
		"  - name: Test",
		"    run: go test ./...",
		"artifacts:",
		"  - path: dist/**",
		"    version:",
		"      template: 1.2.{build_number}",
		"      channel: latest",
		"  - reports/*.xml",
	}, "\n")
	pf, err := Parse([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if pf.Pipeline.Name != "backend-ci" {
		t.Errorf("expected pipeline name backend-ci, got %q", pf.Pipeline.Name)
	}
	if pf.Pipeline.Image != "golang:1.24" {
		t.Errorf("expected pipeline image golang:1.24, got %q", pf.Pipeline.Image)
	}
	if pf.Pipeline.ApplicationVersion == nil || pf.Pipeline.ApplicationVersion.Template != "0.4.{build_number}" {
		t.Fatalf("application version=%#v, want template", pf.Pipeline.ApplicationVersion)
	}
	if pf.Artifacts.Declarations[0].Version == nil {
		t.Fatalf("expected first artifact declaration version config")
	}
	if pf.Artifacts.Declarations[0].Version.Template != "1.2.{build_number}" {
		t.Errorf("expected artifact version template 1.2.{build_number}, got %q", pf.Artifacts.Declarations[0].Version.Template)
	}
	if pf.Artifacts.Declarations[0].Version.Channel != "latest" {
		t.Errorf("expected artifact version channel latest, got %q", pf.Artifacts.Declarations[0].Version.Channel)
	}
	if pf.Env["KEY"] != "value" {
		t.Errorf("expected top-level env KEY=value")
	}
	if len(pf.Steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(pf.Steps))
	}
	if pf.Steps[0].WorkingDir != "backend" {
		t.Errorf("expected working_dir backend, got %q", pf.Steps[0].WorkingDir)
	}
	if pf.Steps[0].TimeoutSeconds == nil || *pf.Steps[0].TimeoutSeconds != 300 {
		t.Errorf("expected timeout_seconds 300")
	}
	if pf.Steps[0].Env["FOO"] != "bar" {
		t.Errorf("expected step env FOO=bar")
	}
	if pf.Steps[1].TimeoutSeconds != nil {
		t.Errorf("expected nil timeout_seconds for step 2")
	}
	if len(pf.Artifacts.Paths) != 2 {
		t.Fatalf("expected 2 artifact paths, got %d", len(pf.Artifacts.Paths))
	}
	if pf.Artifacts.Paths[0] != "dist/**" {
		t.Errorf("expected first artifact path dist/**, got %q", pf.Artifacts.Paths[0])
	}
}

func TestParse_CommandAliasForRun(t *testing.T) {
	yaml := `
version: 1
steps:
  - name: run
    command: ./scripts/run.sh
`
	pf, err := Parse([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if len(pf.Steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(pf.Steps))
	}
	if pf.Steps[0].Run != "./scripts/run.sh" {
		t.Fatalf("expected run to be aliased from command, got %q", pf.Steps[0].Run)
	}
}

func TestParse_DependsOnPreservesOmittedAndExplicitEmpty(t *testing.T) {
	pf, err := ParseAndValidate([]byte(`
version: 1
steps:
  - name: omitted
    run: true
  - name: explicit root
    depends_on: []
    run: true
`))
	if err != nil {
		t.Fatalf("parse and validate: %v", err)
	}
	if pf.Steps[0].DependsOn != nil {
		t.Fatalf("omitted depends_on=%#v, want nil", pf.Steps[0].DependsOn)
	}
	if pf.Steps[1].DependsOn == nil || len(*pf.Steps[1].DependsOn) != 0 {
		t.Fatalf("explicit empty depends_on=%#v, want non-nil empty list", pf.Steps[1].DependsOn)
	}
}

func TestResolve_ExplicitDependenciesOverrideFrontier(t *testing.T) {
	resolved := resolvePipelineReferenceExample(t, "dependencies")
	assertResolvedDependencies(t, resolved, "Check source", nil)
	assertResolvedDependencies(t, resolved, "Check tools", nil)
	assertResolvedDependencies(t, resolved, "List files", []string{"node-000"})
	assertResolvedDependencies(t, resolved, "Report tools", []string{"node-001"})
	assertResolvedDependencies(t, resolved, "Report inspection", []string{"node-001", "node-002"})
	assertResolvedDependencies(t, resolved, "Finish", []string{"node-003", "node-004"})
}

func TestPipelineReferenceCommandExample(t *testing.T) {
	resolved := resolvePipelineReferenceExample(t, "command")
	if resolved.Name != "proof" || resolved.Image != "alpine:3.20" || len(resolved.Steps) != 2 {
		t.Fatalf("unexpected pipeline metadata or step count: %#v", resolved)
	}
	write, show := resolved.Steps[0], resolved.Steps[1]
	if write.Image != "" || write.Env["GREETING"] != "welcome" || write.WorkingDir != "." || write.TimeoutSeconds != 30 {
		t.Errorf("unexpected write step: %#v", write)
	}
	if show.Image != "alpine:3.21" || show.Env["GREETING"] != "hello" || show.Run != `printf '%s\n' "$GREETING"` {
		t.Errorf("unexpected show step: %#v", show)
	}
}

func TestPipelineReferenceCacheExample(t *testing.T) {
	resolved := resolvePipelineReferenceExample(t, "cache")
	if len(resolved.Steps) != 2 {
		t.Fatalf("expected test and vet steps, got %d steps", len(resolved.Steps))
	}
	testCache, vetCache := resolved.Steps[0].Cache, resolved.Steps[1].Cache
	if testCache == nil || testCache.Preset != "go" || testCache.Policy != domain.CachePolicyPullPush ||
		testCache.ComponentPolicies["go-module"] != domain.CachePolicyPullPush || testCache.ComponentPolicies["go-build"] != domain.CachePolicyOff {
		t.Errorf("test should inherit the pipeline cache: %#v", testCache)
	}
	if vetCache == nil || vetCache.Preset != "go" || vetCache.Policy != domain.CachePolicyPull ||
		vetCache.ComponentPolicies["go-module"] != domain.CachePolicyPull || vetCache.ComponentPolicies["go-build"] != domain.CachePolicyPull {
		t.Errorf("vet should replace the pipeline cache: %#v", vetCache)
	}
}

func TestPipelineReferenceOutputExamples(t *testing.T) {
	for _, example := range []struct {
		id, name, path, content, version, releaseImage, image, command string
		release                                                        bool
		platformCount                                                  int
	}{
		{id: "versioned-artifact", name: "proof", path: "proof.txt", content: "artifact ready", version: "1.0.42",
			command: `printf '%s\n' 'artifact ready' > proof.txt`},
		{id: "artifact-only-release", name: "api-version", path: "dist/api-version.txt", content: "1.4.42", version: "1.4.42", release: true,
			command: `mkdir -p dist && printf '%s\n' "$COYOTE_APPLICATION_VERSION" > dist/api-version.txt`},
		{id: "image-build-artifact-input", name: "proof", path: "proof.txt", content: "image input ready", version: "1.1.42", image: "docs/proof",
			command: `printf '%s\n' 'image input ready' > proof.txt`},
		{id: "artifact-and-image-release", name: "release-proof", path: "proof.txt", content: "2.0.42", version: "2.0.42", release: true, releaseImage: "Build release image", image: "docs/release-proof", platformCount: 2,
			command: `printf '%s\n' "$COYOTE_APPLICATION_VERSION" > proof.txt`},
	} {
		t.Run(example.id, func(t *testing.T) {
			resolved := resolvePipelineReferenceExample(t, example.id)
			if len(resolved.Steps) == 0 || len(resolved.Steps[0].ArtifactDecls) != 1 {
				t.Fatalf("expected one producer declaration, got %#v", resolved.Steps)
			}
			producer := resolved.Steps[0]
			declaration := producer.ArtifactDecls[0]
			if declaration.Name != example.name || declaration.Path != example.path {
				t.Fatalf("unexpected producer declaration: %#v", declaration)
			}
			build := domain.Build{BuildNumber: 42}
			applicationVersion, versionErr := versioning.ResolveApplicationVersion(resolved.ApplicationVersion, build)
			if versionErr != nil {
				t.Fatal(versionErr)
			}
			outputVersion := applicationVersion
			if declaration.Version != nil {
				outputVersion, versionErr = versioning.ResolveArtifactVersionTemplate(declaration.Version.Template, build)
				if versionErr != nil {
					t.Fatal(versionErr)
				}
			}
			if outputVersion != example.version {
				t.Fatalf("resolved version = %q, want %q", outputVersion, example.version)
			}
			if example.release {
				release := resolved.Release
				if release == nil || strings.Join(release.Artifacts, ",") != example.name || strings.Join(release.Images, ",") != example.releaseImage || release.AutoChannel != "latest" ||
					len(resolved.Artifacts.Declarations) != 1 || resolved.Artifacts.Declarations[0].Path != declaration.Path || declaration.Version != nil {
					t.Fatalf("unexpected release or output declarations: %#v, %#v", release, resolved.Artifacts)
				}
			} else if resolved.Release != nil {
				t.Fatalf("unexpected release: %#v", resolved.Release)
			}
			if example.image != "" {
				if len(resolved.Steps) != 2 {
					t.Fatalf("expected producer and image steps, got %d", len(resolved.Steps))
				}
				consumer := resolved.Steps[1]
				image := consumer.RemoteImageBuild
				wantInput := domain.ImageBuildArtifactInput{Name: example.name, Destination: "inputs/proof.txt"}
				if consumer.ExecutionKind != domain.ExecutionKindImageBuild || strings.Join(consumer.DependsOnNodeIDs, ",") != producer.NodeID || image == nil ||
					image.TargetImageReference != example.image || image.ContextPath != "." || image.DockerfilePath != "Dockerfile" || len(image.Platforms) != example.platformCount ||
					len(image.ArtifactInputs) != 1 || image.ArtifactInputs[0] != wantInput {
					t.Fatalf("unexpected image step: %#v, spec: %#v", consumer, image)
				}
			}
			if producer.Run != example.command {
				t.Fatalf("documented command differs from test-owned command; refusing to run %q, want %q", producer.Run, example.command)
			}
			workspace := t.TempDir()
			command := exec.Command("sh", "-c", example.command)
			command.Dir = workspace
			command.Env = append(os.Environ(), "COYOTE_APPLICATION_VERSION="+applicationVersion)
			if output, runErr := command.CombinedOutput(); runErr != nil {
				t.Fatalf("run documented producer: %v: %s", runErr, output)
			}
			content, readErr := os.ReadFile(filepath.Join(workspace, example.path))
			if readErr != nil || string(content) != example.content+"\n" {
				t.Fatalf("artifact contents = %q, read error = %v", content, readErr)
			}
		})
	}
}

func resolvePipelineReferenceExample(t *testing.T, id string) *ResolvedPipeline {
	t.Helper()
	example, readErr := docexamples.Find(os.DirFS("../../.."), "docs/reference/pipeline.md", id)
	if readErr != nil {
		t.Fatal(readErr)
	}
	resolved, loadErr := LoadAndResolve([]byte(example.YAML))
	if loadErr != nil {
		t.Fatalf("%s: %v", example, loadErr)
	}
	return resolved
}

func TestResolve_ExplicitDependenciesAllowForwardReferences(t *testing.T) {
	resolved := resolvePipelineReferenceExample(t, "forward-reference")
	assertResolvedDependencies(t, resolved, "consumer", []string{"node-001"})
	assertResolvedDependencies(t, resolved, "producer", nil)
}

func assertResolvedDependencies(t *testing.T, resolved *ResolvedPipeline, name string, want []string) {
	t.Helper()
	for _, step := range resolved.Steps {
		if step.Name == name {
			if strings.Join(step.DependsOnNodeIDs, ",") != strings.Join(want, ",") {
				t.Fatalf("step %q dependencies=%#v, want %#v", name, step.DependsOnNodeIDs, want)
			}
			return
		}
	}
	t.Fatalf("step %q not found", name)
}

func TestParse_UnknownField(t *testing.T) {
	yaml := `
version: 1
steps:
  - name: Lint
    run: golangci-lint run
    bogus_field: true
`
	_, err := Parse([]byte(yaml))
	if err == nil {
		t.Fatal("expected parse error for unknown field")
	}
	if _, ok := err.(*ParseError); !ok {
		t.Errorf("expected *ParseError, got %T", err)
	}
}

func TestParse_RejectsLegacyTopLevelReleaseField(t *testing.T) {
	yaml := `
version: 1
release:
  template: 1.2.{build_number}
steps:
  - name: Lint
    run: golangci-lint run
`
	_, err := Parse([]byte(yaml))
	if err == nil {
		t.Fatal("expected parse error for legacy top-level release field")
	}
	if _, ok := err.(*ParseError); !ok {
		t.Fatalf("expected *ParseError, got %T", err)
	}
}

func TestParse_InvalidYAML(t *testing.T) {
	yaml := `{{{not valid yaml`
	_, err := Parse([]byte(yaml))
	if err == nil {
		t.Fatal("expected parse error for invalid YAML")
	}
}

func TestParse_SingleYAMLDocument(t *testing.T) {
	const pipelineYAML = "version: 1\nsteps: [{name: Build, run: make build}]\n"
	for _, test := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "markers and comments", input: "# pipeline\n---\n" + pipelineYAML + "...\n# end\n  \n"},
		{name: "trailing comment", input: pipelineYAML + "\n# end\n"},
		{name: "second pipeline", input: pipelineYAML + "---\n" + pipelineYAML, want: "exactly one YAML document"},
		{name: "empty second document", input: pipelineYAML + "...\n---\n# empty\n", want: "exactly one YAML document"},
		{name: "malformed second document", input: pipelineYAML + "---\nsteps: [\n", want: "invalid trailing YAML after pipeline document"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := ParseAndValidate([]byte(test.input))
			if test.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if _, ok := err.(*ParseError); !ok {
				t.Fatalf("expected *ParseError, got %T: %v", err, err)
			}
			assertContains(t, err.Error(), test.want)
		})
	}
}

func TestParseAndValidate_Valid(t *testing.T) {
	yaml := `
version: 1
steps:
  - name: Build
    run: make build
`
	pf, err := ParseAndValidate([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pf.Version != 1 {
		t.Errorf("expected version 1, got %d", pf.Version)
	}
}

func TestParseAndValidate_BadVersion(t *testing.T) {
	yaml := `
version: 2
steps:
  - name: Build
    run: make build
`
	_, err := ParseAndValidate([]byte(yaml))
	if err == nil {
		t.Fatal("expected validation error for version 2")
	}
}

func TestResolve_EnvMerge(t *testing.T) {
	yaml := `
version: 1
env:
  GLOBAL: one
  SHARED: from-pipeline
steps:
  - name: Step1
    run: echo hello
    env:
      SHARED: from-step
      LOCAL: step-only
  - name: Step2
    run: echo world
`
	pf, err := ParseAndValidate([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	rp := Resolve(pf)

	if rp.Steps[0].Env["GLOBAL"] != "one" {
		t.Errorf("step1 should inherit GLOBAL=one")
	}
	if rp.Steps[0].Env["SHARED"] != "from-step" {
		t.Errorf("step1 SHARED should be overridden to from-step, got %q", rp.Steps[0].Env["SHARED"])
	}
	if rp.Steps[0].Env["LOCAL"] != "step-only" {
		t.Errorf("step1 should have LOCAL=step-only")
	}
	if rp.Steps[1].Env["GLOBAL"] != "one" {
		t.Errorf("step2 should inherit GLOBAL=one")
	}
	if rp.Steps[1].Env["SHARED"] != "from-pipeline" {
		t.Errorf("step2 SHARED should remain from-pipeline, got %q", rp.Steps[1].Env["SHARED"])
	}
	if _, ok := rp.Steps[1].Env["LOCAL"]; ok {
		t.Errorf("step2 should not have LOCAL")
	}
}

func TestResolve_PipelineName(t *testing.T) {
	yaml := `
version: 1
pipeline:
  name: my-pipeline
steps:
  - name: Build
    run: make
`
	pf, _ := ParseAndValidate([]byte(yaml))
	rp := Resolve(pf)
	if rp.Name != "my-pipeline" {
		t.Errorf("expected pipeline name my-pipeline, got %q", rp.Name)
	}
}

func TestResolve_PipelineImage(t *testing.T) {
	yaml := `
version: 1
pipeline:
  name: my-pipeline
  image: golang:1.24
steps:
  - name: Build
    run: make
`
	pf, _ := ParseAndValidate([]byte(yaml))
	rp := Resolve(pf)
	if rp.Image != "golang:1.24" {
		t.Errorf("expected pipeline image golang:1.24, got %q", rp.Image)
	}
}

func TestResolve_PipelineImage_Optional(t *testing.T) {
	yaml := `
version: 1
pipeline:
  name: my-pipeline
steps:
  - name: Build
    run: make
`
	pf, _ := ParseAndValidate([]byte(yaml))
	rp := Resolve(pf)
	if rp.Image != "" {
		t.Errorf("expected empty pipeline image when not configured, got %q", rp.Image)
	}
}

func TestResolve_TimeoutSeconds(t *testing.T) {
	yaml := `
version: 1
steps:
  - name: WithTimeout
    run: sleep 10
    timeout_seconds: 60
  - name: NoTimeout
    run: echo fast
`
	pf, _ := ParseAndValidate([]byte(yaml))
	rp := Resolve(pf)
	if rp.Steps[0].TimeoutSeconds != 60 {
		t.Errorf("expected timeout 60, got %d", rp.Steps[0].TimeoutSeconds)
	}
	if rp.Steps[1].TimeoutSeconds != 0 {
		t.Errorf("expected timeout 0, got %d", rp.Steps[1].TimeoutSeconds)
	}
}

func TestLoadAndResolve_FullRoundTrip(t *testing.T) {
	yaml := `
version: 1
pipeline:
  name: backend-ci
env:
  CI: "true"
steps:
  - name: Lint
    run: golangci-lint run
    working_dir: backend
    timeout_seconds: 300
    env:
      LINT_STRICT: "1"
  - name: Test
    run: go test ./...
    env:
      CI: "true"
`
	rp, err := LoadAndResolve([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rp.Name != "backend-ci" {
		t.Errorf("name: got %q", rp.Name)
	}
	if len(rp.Steps) != 2 {
		t.Fatalf("steps: expected 2, got %d", len(rp.Steps))
	}
	if rp.Steps[0].WorkingDir != "backend" {
		t.Errorf("step0 working_dir: got %q", rp.Steps[0].WorkingDir)
	}
	if rp.Steps[0].Env["CI"] != "true" {
		t.Errorf("step0 should inherit CI=true from pipeline env")
	}
	if rp.Steps[0].Env["LINT_STRICT"] != "1" {
		t.Errorf("step0 should have LINT_STRICT=1")
	}
}

func TestResolve_Artifacts(t *testing.T) {
	yaml := `
version: 1
steps:
  - name: Build
    run: make build
artifacts:
  - dist/**
  - reports/*.xml
`

	pf, err := ParseAndValidate([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	rp := Resolve(pf)
	if len(rp.Artifacts.Paths) != 2 {
		t.Fatalf("expected 2 resolved artifact paths, got %d", len(rp.Artifacts.Paths))
	}
	if rp.Artifacts.Paths[0] != "dist/**" || rp.Artifacts.Paths[1] != "reports/*.xml" {
		t.Fatalf("unexpected artifact paths: %#v", rp.Artifacts.Paths)
	}
}

func TestParse_Artifacts_ObjectForm(t *testing.T) {
	yaml := `
version: 1
steps:
  - name: Build
    run: make build
artifacts:
  - path: pipeline.txt
  - path: success.doc
`

	pf, err := ParseAndValidate([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected parse/validate error: %v", err)
	}

	if len(pf.Artifacts.Paths) != 2 {
		t.Fatalf("expected 2 artifact paths, got %d", len(pf.Artifacts.Paths))
	}
	if pf.Artifacts.Paths[0] != "pipeline.txt" || pf.Artifacts.Paths[1] != "success.doc" {
		t.Fatalf("unexpected artifact paths: %#v", pf.Artifacts.Paths)
	}
}

func TestParse_ArtifactDeclarationContract(t *testing.T) {
	for _, scope := range []struct {
		name   string
		indent string
	}{
		{name: "root"},
		{name: "step", indent: "    "},
	} {
		t.Run(scope.name, func(t *testing.T) {
			parse := func(value string) (*PipelineFile, error) {
				return ParseAndValidate([]byte("version: 1\nsteps:\n  - name: Build\n    run: make build\n" + scope.indent + "artifacts: " + value + "\n"))
			}
			assertRejected := func(t *testing.T, value, want string) {
				t.Helper()
				_, err := parse(value)
				if _, ok := err.(*ParseError); !ok {
					t.Fatalf("expected *ParseError, got %T: %v", err, err)
				}
				assertContains(t, err.Error(), "artifacts:")
				assertContains(t, err.Error(), want)
			}
			for _, form := range []struct {
				name   string
				prefix string
				suffix string
			}{
				{name: "object"},
				{name: "mixed list", prefix: "[out.log, ", suffix: "]"},
				{name: "wrapped object", prefix: "{paths: ", suffix: "}"},
				{name: "wrapped mixed list", prefix: "{paths: [out.log, ", suffix: "]}"},
			} {
				t.Run(form.name, func(t *testing.T) {
					for _, test := range []struct{ name, object, want string }{
						{"unknown field", `{path: out.tgz, lable: release}`, `unknown artifact fields: ["lable"]`},
						{"unknown version field", `{path: out.tgz, version: {templat: "1.2.3"}}`, `unknown artifact version fields: ["templat"]`},
						{"unsupported type", `{path: out.tgz, type: npm}`, `unsupported artifact type "npm"`},
						{"blank type", `{path: out.tgz, type: " "}`, `unsupported artifact type " "`},
					} {
						t.Run(test.name, func(t *testing.T) {
							assertRejected(t, form.prefix+test.object+form.suffix, test.want)
						})
					}
				})
			}
			for _, test := range []struct{ value, want string }{
				{`{paths: out.tgz, type: generic}`, "paths must be the only property"},
				{`{path: ignored.tgz, paths: out.tgz}`, "paths must be the only property"},
				{`{paths: out.tgz, paths: another.tgz}`, "paths must be the only property"},
				{`{paths: {paths: out.tgz}}`, "cannot be nested"},
				{`{paths: [{path: out.tgz, paths: ignored.tgz}]}`, "cannot be nested"},
				{`[{paths: out.tgz}]`, "only allowed directly under artifacts"},
				{`{<<: {path: out.log, lable: release}}`, `unknown artifact fields: ["lable"]`},
				{`[&output {path: out.log}, {<<: *output, version: {templat: "1.2.3"}}]`, `unknown artifact version fields: ["templat"]`},
			} {
				t.Run(test.value, func(t *testing.T) { assertRejected(t, test.value, test.want) })
			}
			for _, test := range []struct {
				value string
				paths []string
				types []domain.ArtifactType
			}{
				{`out.log`, []string{"out.log"}, []domain.ArtifactType{""}},
				{`{path: out.tgz, type: unknown}`, []string{"out.tgz"}, []domain.ArtifactType{domain.ArtifactTypeUnknown}},
				{`{paths: out.log}`, []string{"out.log"}, []domain.ArtifactType{""}},
				{`{paths: {path: out.tgz, type: " npm_package "}}`, []string{"out.tgz"}, []domain.ArtifactType{domain.ArtifactTypeNPMPackage}},
				{`{paths: [out.log, {path: out.tgz, type: docker_image, version: {template: "1.2.3", channel: stable}}]}`, []string{"out.log", "out.tgz"}, []domain.ArtifactType{"", domain.ArtifactTypeDockerImage}},
				{`[&output {path: out.log, type: generic}, {<<: *output, path: next.log}, {path: raw.log, type: null, version: null}]`, []string{"out.log", "next.log", "raw.log"}, []domain.ArtifactType{domain.ArtifactTypeGeneric, domain.ArtifactTypeGeneric, ""}},
			} {
				t.Run(test.value, func(t *testing.T) {
					pf, err := parse(test.value)
					if err != nil {
						t.Fatal(err)
					}
					artifacts := pf.Artifacts
					if scope.indent != "" {
						artifacts = pf.Steps[0].Artifacts
					}
					if !slices.Equal(artifacts.Paths, test.paths) || len(artifacts.Declarations) != len(test.types) {
						t.Fatalf("unexpected artifact declarations: %#v", artifacts)
					}
					for idx, declaration := range artifacts.Declarations {
						if declaration.Path != test.paths[idx] || declaration.Type != test.types[idx] {
							t.Errorf("unexpected artifact declaration: %#v", declaration)
						}
					}
				})
			}
		})
	}
}

func TestParse_ArtifactVersionApplicationVersionOptOut(t *testing.T) {
	pf, err := ParseAndValidate([]byte(`
version: 1
steps:
  - name: build
    run: make
artifacts:
  - path: dist/app.tgz
    version:
      inherit_application_version: false
`))
	if err != nil {
		t.Fatalf("parse and validate opt-out declaration: %v", err)
	}
	version := pf.Artifacts.Declarations[0].Version
	if version == nil || version.InheritApplicationVersion == nil || *version.InheritApplicationVersion {
		t.Fatalf("opt-out declaration=%#v, want explicit false", version)
	}
}

func TestResolve_CachePipelineDefaultAndStepOverride(t *testing.T) {
	yaml := "version: 1\n" +
		"pipeline:\n" +
		"  cache:\n" +
		"    preset: go\n" +
		"    policy: pull-push\n" +
		"steps:\n" +
		"  - name: test\n" +
		"    run: go test ./...\n" +
		"  - name: lint\n" +
		"    run: golangci-lint run\n" +
		"    cache:\n" +
		"      preset: node\n" +
		"      policy: pull\n"

	pf, err := ParseAndValidate([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	rp := Resolve(pf)

	if rp.Cache == nil {
		t.Fatal("expected pipeline cache to be resolved")
	}
	if len(rp.Steps) != 2 {
		t.Fatalf("expected two steps, got %d", len(rp.Steps))
	}

	if rp.Steps[0].Cache == nil {
		t.Fatal("expected step 0 to inherit pipeline cache")
	}
	if rp.Steps[0].Cache.Preset != "go" {
		t.Fatalf("expected step 0 preset go, got %#v", rp.Steps[0].Cache.Preset)
	}

	if rp.Steps[1].Cache == nil {
		t.Fatal("expected step 1 cache override to resolve")
	}
	if rp.Steps[1].Cache.Preset != "node" {
		t.Fatalf("expected step 1 preset node, got %#v", rp.Steps[1].Cache.Preset)
	}
	if rp.Steps[1].Cache.Policy != "pull" {
		t.Fatalf("expected step 1 policy pull, got %#v", rp.Steps[1].Cache.Policy)
	}
}

func TestResolve_CachePresetAndDefaultPolicy(t *testing.T) {
	yaml := `
version: 1
steps:
  - name: test-job
    run: go test ./...
    cache:
      preset: python-uv
`

	pf, err := ParseAndValidate([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	rp := Resolve(pf)

	if rp.Steps[0].Cache == nil {
		t.Fatal("expected cache to resolve")
	}
	if rp.Steps[0].Cache.Preset != "python-uv" {
		t.Fatalf("expected python-uv preset, got %#v", rp.Steps[0].Cache.Preset)
	}
	if rp.Steps[0].Cache.Policy != "pull-push" {
		t.Fatalf("expected default policy pull-push, got %#v", rp.Steps[0].Cache.Policy)
	}
}

func TestResolve_CacheComponentPolicyOverridesAreFullyResolved(t *testing.T) {
	yaml := `
version: 1
steps:
  - name: Backend Dependencies
    run: go mod download
    cache:
      preset: go
      policy: pull
      components:
        go-module: pull-push
  - name: Backend Test
    run: go test ./...
    cache:
      preset: go
      policy: pull
      components:
        go-build: pull-push
`
	pipeline, err := LoadAndResolve([]byte(yaml))
	if err != nil {
		t.Fatalf("load and resolve pipeline: %v", err)
	}

	dependencies := pipeline.Steps[0].Cache
	if dependencies == nil {
		t.Fatal("expected dependencies cache")
	}
	if dependencies.ComponentPolicies["go-module"] != domain.CachePolicyPullPush || dependencies.ComponentPolicies["go-build"] != domain.CachePolicyPull {
		t.Fatalf("dependencies component policies=%#v", dependencies.ComponentPolicies)
	}

	testStep := pipeline.Steps[1].Cache
	if testStep == nil {
		t.Fatal("expected test cache")
	}
	if testStep.ComponentPolicies["go-module"] != domain.CachePolicyPull || testStep.ComponentPolicies["go-build"] != domain.CachePolicyPullPush {
		t.Fatalf("test component policies=%#v", testStep.ComponentPolicies)
	}
}

func TestParseAndValidate_Artifacts_SimpleListEndToEnd(t *testing.T) {
	yaml := `
version: 1
pipeline:
  name: my-pipeline
steps:
  - name: greet
    run: echo "Hello from pipeline" > pipeline.txt
  - name: build
    run: echo "Hell yeah" > success.doc
artifacts:
  - pipeline.txt
  - success.doc
`

	pf, err := ParseAndValidate([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected parse/validate error: %v", err)
	}

	if len(pf.Artifacts.Paths) != 2 {
		t.Fatalf("expected 2 artifact paths, got %d", len(pf.Artifacts.Paths))
	}
	if pf.Artifacts.Paths[0] != "pipeline.txt" || pf.Artifacts.Paths[1] != "success.doc" {
		t.Fatalf("unexpected artifact paths: %#v", pf.Artifacts.Paths)
	}
}

func TestResolve_StepLevelArtifacts(t *testing.T) {
	yaml := `
version: 1
steps:
  - name: Build
    run: make build
    artifacts:
      - dist/**
      - build/output.tar.gz
  - name: Test
    run: go test ./...
artifacts:
  - reports/*.xml
`
	pf, err := ParseAndValidate([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	rp := Resolve(pf)

	if len(rp.Steps[0].ArtifactPaths) != 2 {
		t.Fatalf("expected 2 step-level artifact paths on step 0, got %d", len(rp.Steps[0].ArtifactPaths))
	}
	if rp.Steps[0].ArtifactPaths[0] != "dist/**" {
		t.Fatalf("expected dist/**, got %q", rp.Steps[0].ArtifactPaths[0])
	}

	if len(rp.Steps[1].ArtifactPaths) != 0 {
		t.Fatalf("expected 0 step-level artifact paths on step 1, got %d", len(rp.Steps[1].ArtifactPaths))
	}

	if len(rp.Artifacts.Paths) != 1 {
		t.Fatalf("expected 1 pipeline-level artifact path, got %d", len(rp.Artifacts.Paths))
	}
	if rp.Artifacts.Paths[0] != "reports/*.xml" {
		t.Fatalf("expected reports/*.xml, got %q", rp.Artifacts.Paths[0])
	}
}

func TestParseAndResolve_TypedArtifactDeclarations(t *testing.T) {
	yaml := strings.Join([]string{
		"version: 1",
		"steps:",
		"  - name: Build image",
		"    run: docker build -t app .",
		"    artifacts:",
		"      - path: images/backend-image.tar",
		"        name: coyote-ci/backend",
		"        type: docker_image",
		"      - path: reports/junit.xml",
		"        type: generic",
		"        version:",
		"          template: 3.1.{build_number}",
		"          channel: latest",
		"artifacts:",
		"  - path: releases/summary.txt",
		"    type: generic",
	}, "\n")

	pf, err := ParseAndValidate([]byte(yaml))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pf.Steps[0].Artifacts.Declarations) != 2 {
		t.Fatalf("expected 2 typed declarations, got %d", len(pf.Steps[0].Artifacts.Declarations))
	}
	if pf.Steps[0].Artifacts.Declarations[0].Type != domain.ArtifactTypeDockerImage {
		t.Fatalf("expected docker_image declaration, got %q", pf.Steps[0].Artifacts.Declarations[0].Type)
	}
	if pf.Steps[0].Artifacts.Declarations[0].Name != "coyote-ci/backend" {
		t.Fatalf("expected named declaration, got %q", pf.Steps[0].Artifacts.Declarations[0].Name)
	}
	if pf.Steps[0].Artifacts.Declarations[1].Version == nil {
		t.Fatal("expected step artifact version declaration")
	}
	if pf.Steps[0].Artifacts.Declarations[1].Version.Template != "3.1.{build_number}" {
		t.Fatalf("expected generated version template, got %#v", pf.Steps[0].Artifacts.Declarations[1].Version)
	}
	if pf.Steps[0].Artifacts.Declarations[1].Version.Channel != "latest" {
		t.Fatalf("expected generated version channel latest, got %#v", pf.Steps[0].Artifacts.Declarations[1].Version)
	}

	rp := Resolve(pf)
	if len(rp.Steps[0].ArtifactDecls) != 2 {
		t.Fatalf("expected 2 resolved artifact declarations, got %d", len(rp.Steps[0].ArtifactDecls))
	}
	if rp.Steps[0].ArtifactDecls[0].Type != domain.ArtifactTypeDockerImage {
		t.Fatalf("expected resolved docker_image declaration, got %q", rp.Steps[0].ArtifactDecls[0].Type)
	}
	if rp.Steps[0].ArtifactDecls[0].Name != "coyote-ci/backend" {
		t.Fatalf("expected resolved artifact name, got %q", rp.Steps[0].ArtifactDecls[0].Name)
	}
	if rp.Steps[0].ArtifactDecls[1].Version == nil || rp.Steps[0].ArtifactDecls[1].Version.Template != "3.1.{build_number}" {
		t.Fatalf("expected resolved artifact version template, got %#v", rp.Steps[0].ArtifactDecls[1].Version)
	}
	if len(rp.Artifacts.Declarations) != 1 || rp.Artifacts.Declarations[0].Type != domain.ArtifactTypeGeneric {
		t.Fatalf("expected one generic pipeline-level declaration, got %#v", rp.Artifacts.Declarations)
	}
}
