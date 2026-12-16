package pipeline

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"github.com/coyote-ci/coyote-ci/backend/internal/testutil/docexamples"
	"github.com/coyote-ci/coyote-ci/backend/internal/versioning"
	"gopkg.in/yaml.v3"
)

func TestDocumentationExamples(t *testing.T) {
	examples, err := docexamples.Discover(os.DirFS("../../.."))
	if err != nil {
		t.Fatal(err)
	}
	sha, ref := "0123456789abcdef0123456789abcdef01234567", "main"
	build := domain.Build{BuildNumber: 42, SourceSHA: &sha, SourceRef: &ref}
	workspaces := map[string]fstest.MapFS{}
	for _, example := range examples {
		if example.Kind != docexamples.Complete && example.Kind != docexamples.Invalid {
			continue
		}
		t.Run(example.ID, func(t *testing.T) {
			if validationErr := validateDocumentationExample(t, example, build, workspaces[example.ID]); validationErr != nil {
				t.Fatal(validationErr)
			}
		})
	}
}

func validateDocumentationExample(t *testing.T, example docexamples.Example, build domain.Build, files fstest.MapFS) error {
	t.Helper()
	if err := checkDocumentationExample(t, example, build, files); err != nil {
		return fmt.Errorf("%s: %w", example, err)
	}
	return nil
}

func checkDocumentationExample(t *testing.T, example docexamples.Example, build domain.Build, files fstest.MapFS) error {
	t.Helper()
	resolved, loadErr := LoadAndResolve([]byte(example.YAML))
	if example.Kind == docexamples.Invalid {
		if loadErr == nil {
			return fmt.Errorf("expected parser or validation error containing %q, but the example passed", example.Expect)
		}
		if !strings.Contains(loadErr.Error(), example.Expect) {
			return fmt.Errorf("expected parser or validation error containing %q: %w", example.Expect, loadErr)
		}
		return nil
	}
	if loadErr != nil {
		return loadErr
	}
	decoder := yaml.NewDecoder(strings.NewReader(example.YAML))
	var document yaml.Node
	if decodeErr := decoder.Decode(&document); decodeErr != nil {
		return decodeErr
	}
	if extraErr := decoder.Decode(&document); !errors.Is(extraErr, io.EOF) {
		if extraErr != nil {
			return fmt.Errorf("expected a single YAML document: %w", extraErr)
		}
		return fmt.Errorf("expected a single YAML document, found another document")
	}
	return checkDocumentationVersions(t, resolved, build, files)
}

func checkDocumentationVersions(t *testing.T, resolved *ResolvedPipeline, build domain.Build, files fstest.MapFS) error {
	t.Helper()
	config := resolved.ApplicationVersion
	if config.File != "" {
		if len(files) == 0 {
			return fmt.Errorf("pipeline.application_version.file %q needs a test-owned workspace fixture", config.File)
		}
		workspace := t.TempDir()
		if copyErr := os.CopyFS(workspace, files); copyErr != nil {
			return fmt.Errorf("prepare version workspace fixture: %w", copyErr)
		}
		if _, readErr := versioning.ReadApplicationVersionFile(workspace, config.File); readErr != nil {
			return fmt.Errorf("pipeline.application_version.file %q in workspace fixture: %w", config.File, readErr)
		}
	} else if !config.Empty() {
		if _, resolveErr := versioning.ResolveApplicationVersion(config, build); resolveErr != nil {
			return fmt.Errorf("resolve pipeline.application_version: %w", resolveErr)
		}
	}
	checkArtifacts := func(location string, declarations []domain.ArtifactDeclaration) error {
		for _, declaration := range declarations {
			if declaration.Version != nil && declaration.Version.Template != "" {
				if _, resolveErr := versioning.ResolveArtifactVersionTemplate(declaration.Version.Template, build); resolveErr != nil {
					return fmt.Errorf("%s artifact %q version: %w", location, declaration.Path, resolveErr)
				}
			}
		}
		return nil
	}
	if err := checkArtifacts("pipeline", resolved.Artifacts.Declarations); err != nil {
		return err
	}
	for _, step := range resolved.Steps {
		if err := checkArtifacts(fmt.Sprintf("step %q", step.Name), step.ArtifactDecls); err != nil {
			return err
		}
	}
	return nil
}

func TestDocumentationExampleValidation(t *testing.T) {
	const valid = "version: 1\nsteps: [{name: Check, run: 'true'}]\n"
	const fileVersion = valid + "pipeline: {application_version: {file: version/VERSION}}\n"
	const gitVersion = valid + "pipeline: {application_version: {template: '1.0.0-{git_short_sha}'}}\n"
	const artifactVersion = "version: 1\nsteps:\n  - name: Check\n    run: 'true'\n    artifacts:\n      - name: proof\n        path: proof.txt\n        version: {template: '{git_sha}'}\n"
	sha := "abcdef123456"
	for _, test := range []struct {
		name, body, expect, want string
		build                    domain.Build
		files                    fstest.MapFS
	}{
		{name: "malformed YAML", body: "version: [", want: "yaml:"},
		{name: "invalid pipeline", body: "version: 2", want: "unsupported version 2"},
		{name: "expected invalid", body: "version: 2", expect: "unsupported version 2"},
		{name: "different validation failure", body: "version: 2", expect: "unknown dependency", want: "unsupported version 2"},
		{name: "invalid now passes", body: valid, expect: "unsupported version", want: "example passed"},
		{name: "second document", body: valid + "---\n" + valid, want: "found another document"},
		{name: "malformed second document", body: valid + "---\nsteps: [", want: "expected a single YAML document: yaml:"},
		{name: "file version fixture", body: fileVersion, files: fstest.MapFS{"version/VERSION": {Data: []byte("1.2.3\n")}}},
		{name: "no workspace fixture", body: fileVersion, want: "version/VERSION\" needs a test-owned workspace fixture"},
		{name: "missing fixture file", body: fileVersion, files: fstest.MapFS{"OTHER": {Data: []byte("1.2.3\n")}}, want: "in workspace fixture: read application version file"},
		{name: "no git metadata", body: gitVersion, want: "requires git sha metadata"},
		{name: "git metadata fixture", body: gitVersion, build: domain.Build{SourceSHA: &sha}},
		{name: "missing artifact metadata", body: artifactVersion, want: `step "Check" artifact "proof.txt" version: artifact version template token {git_sha} requires git sha metadata`},
	} {
		t.Run(test.name, func(t *testing.T) {
			example := docexamples.Example{Path: "docs/example.md", Line: 12, ID: "fixture", Kind: docexamples.Complete, YAML: test.body}
			if test.expect != "" {
				example.Kind, example.Expect = docexamples.Invalid, test.expect
			}
			err := validateDocumentationExample(t, example, test.build, test.files)
			if test.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), "docs/example.md:12: fixture: ") || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validation error = %v, want location, ID, and %q", err, test.want)
			}
		})
	}
}
