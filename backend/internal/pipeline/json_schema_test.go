package pipeline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"gopkg.in/yaml.v3"
)

const pipelineJSONSchemaPath = "../../../schemas/pipeline.schema.json"

func loadPipelineJSONSchema(t *testing.T) *jsonschema.Resolved {
	t.Helper()
	data, err := os.ReadFile(pipelineJSONSchemaPath)
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if decodeErr := json.Unmarshal(data, &schema); decodeErr != nil {
		t.Fatalf("decode pipeline JSON Schema: %v", decodeErr)
	}
	if schema.Schema != "http://json-schema.org/draft-07/schema#" {
		t.Fatalf("pipeline schema draft = %q, want Draft-07", schema.Schema)
	}
	resolved, resolveErr := schema.Resolve(nil)
	if resolveErr != nil {
		t.Fatalf("resolve pipeline JSON Schema: %v", resolveErr)
	}
	return resolved
}

func TestPipelineJSONSchemaDraft07Structure(t *testing.T) {
	metaData, err := os.ReadFile("testdata/draft-07-meta-schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var metaSchema jsonschema.Schema
	if decodeErr := json.Unmarshal(metaData, &metaSchema); decodeErr != nil {
		t.Fatalf("decode Draft-07 meta-schema: %v", decodeErr)
	}
	meta, resolveErr := metaSchema.Resolve(nil)
	if resolveErr != nil {
		t.Fatalf("resolve Draft-07 meta-schema: %v", resolveErr)
	}
	data, readErr := os.ReadFile(pipelineJSONSchemaPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	var document any
	if decodeErr := json.Unmarshal(data, &document); decodeErr != nil {
		t.Fatalf("decode pipeline schema document: %v", decodeErr)
	}
	if validationErr := meta.Validate(document); validationErr != nil {
		t.Fatalf("pipeline schema does not conform to Draft-07: %v", validationErr)
	}
}

func validatePipelineSchemaYAML(schema *jsonschema.Resolved, data []byte) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var value any
	if err := decoder.Decode(&value); err != nil {
		return fmt.Errorf("decode YAML for schema: %w", err)
	}
	var trailing yaml.Node
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err != nil {
			return fmt.Errorf("decode trailing YAML for schema: %w", err)
		}
		return fmt.Errorf("schema input must contain exactly one YAML document")
	}
	if _, err := json.Marshal(value); err != nil {
		return fmt.Errorf("YAML is not JSON-compatible: %w", err)
	}
	if err := schema.Validate(value); err != nil {
		return fmt.Errorf("pipeline JSON Schema: %w", err)
	}
	return nil
}

func TestPipelineJSONSchemaRepositoryPipeline(t *testing.T) {
	schema := loadPipelineJSONSchema(t)
	const path = "../../../.coyote/pipeline.yml"
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if schemaErr := validatePipelineSchemaYAML(schema, data); schemaErr != nil {
		t.Errorf("%s: %v", path, schemaErr)
	}
	if _, loadErr := LoadAndResolve(data); loadErr != nil {
		t.Errorf("%s: Coyote validation: %v", path, loadErr)
	}
}

func checkPipelineSchemaParity(t *testing.T, schema *jsonschema.Resolved, yamlText string, schemaRejects bool, coyoteProblem string) *ResolvedPipeline {
	t.Helper()
	data := []byte(yamlText)
	if schemaErr := validatePipelineSchemaYAML(schema, data); (schemaErr != nil) != schemaRejects {
		t.Errorf("schema rejects = %t, want %t; error: %v\nYAML:\n%s", schemaErr != nil, schemaRejects, schemaErr, yamlText)
	}
	resolved, err := LoadAndResolve(data)
	if coyoteProblem == "" {
		if err != nil {
			t.Errorf("Coyote should parse, validate and resolve: %v\nYAML:\n%s", err, yamlText)
		}
	} else if err == nil || !strings.Contains(err.Error(), coyoteProblem) {
		t.Errorf("Coyote error = %v, want %q\nYAML:\n%s", err, coyoteProblem, yamlText)
	}
	return resolved
}

func TestPipelineJSONSchemaArtifactForms(t *testing.T) {
	schema := loadPipelineJSONSchema(t)
	const object = "{path: dist/file, name: output, type: generic, platform: linux/amd64}"
	for _, form := range []struct{ name, value string }{
		{"scalar", "'dist/**'"},
		{"object", object},
		{"strings", "['dist/**', reports/*.xml]"},
		{"objects", "[" + object + ", {path: report.xml, type: unknown}]"},
		{"mixed-list", "['dist/**', " + object + "]"},
		{"wrapped-scalar", "{paths: 'dist/**'}"},
		{"wrapped-object", "{paths: " + object + "}"},
		{"wrapped-strings", "{paths: ['dist/**', reports/*.xml]}"},
		{"wrapped-objects", "{paths: [" + object + "]}"},
		{"wrapped-mixed-list", "{paths: ['dist/**', " + object + "]}"},
		{"empty-list", "[]"},
		{"wrapped-empty-list", "{paths: []}"},
	} {
		t.Run(form.name+"/root", func(t *testing.T) {
			checkPipelineSchemaParity(t, schema, "version: 1\nsteps: [{name: Check, run: 'true'}]\nartifacts: "+form.value, false, "")
		})
		t.Run(form.name+"/step", func(t *testing.T) {
			checkPipelineSchemaParity(t, schema, "version: 1\nsteps: [{name: Check, run: 'true', artifacts: "+form.value+"}]", false, "")
		})
	}
}

func TestPipelineJSONSchemaDependencies(t *testing.T) {
	schema := loadPipelineJSONSchema(t)
	for _, test := range []struct {
		name, dependency string
		count            int
	}{
		{name: "omitted inherits frontier", count: 1},
		{name: "explicit empty clears frontier", dependency: ", depends_on: []"},
		{name: "explicit name replaces frontier", dependency: ", depends_on: [First]", count: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolved := checkPipelineSchemaParity(t, schema, "version: 1\nsteps:\n  - {name: First, run: 'true'}\n  - {name: Second, command: 'true'"+test.dependency+"}", false, "")
			if resolved == nil {
				return
			}
			deps := resolved.Plan.Nodes[1].DependsOnNodeIDs
			if len(deps) != test.count || (test.count == 1 && deps[0] != resolved.Plan.Nodes[0].NodeID) {
				t.Errorf("Second dependencies = %v, want %d predecessors from First", deps, test.count)
			}
		})
	}
}

func TestPipelineJSONSchemaParity(t *testing.T) {
	schema := loadPipelineJSONSchema(t)
	type fixture struct{ name, yaml, coyoteProblem string }
	const (
		version       = "version: 1\n"
		command       = "steps: [{name: Check, run: 'true'}]\n"
		valid         = version + command
		appVersion    = "pipeline: {application_version: {value: '1.2.3-rc.1'}}\n"
		imageFields   = "context: '.', dockerfile: Dockerfile, image: project/service"
		imageStep     = "{name: Image, image_build: {" + imageFields + "}}"
		platformStep  = "{name: Image, image_build: {" + imageFields + ", platforms: [linux/amd64, linux/arm64]}}"
		group         = "{group: {name: Parallel, steps: ["
		groupEnd      = "]}}"
		imagePipeline = version + "steps: [" + imageStep + "]\n"
	)
	for _, category := range []struct {
		name          string
		schemaRejects bool
		fixtures      []fixture
	}{
		{"canonical", false, []fixture{
			{"minimal", valid, ""},
			{"command settings", version + "env: {FLAG: 'true', EMPTY: ''}\npipeline: {name: Pipeline, image: 'alpine:3.20'}\nsteps: [{name: Check, command: 'true', env: {COUNT: '42'}, image: busybox, working_dir: src, timeout_seconds: 1, resource_profile: cpu-large}]", ""},
			{"cache presets and policies", version + "pipeline: {cache: {preset: go, components: {go-module: pull, go-build: push}}}\nsteps: [{name: Go, run: 'true'}, {name: Node, run: 'true', cache: {preset: node, policy: off, components: {node: pull-push}}}, {name: Python, run: 'true', cache: {preset: python-uv, components: {python-uv: off}}}]", ""},
			{"named step glob", version + "steps: [{name: Check, run: 'true', artifacts: {name: report, path: 'report/*.xml'}}]", ""},
			{"artifact template and channel", valid + "artifacts: {paths: {path: proof, type: npm_package, version: {template: '{git_ref}-{build_number}-{git_sha}-{git_short_sha}', channel: next}}}", ""},
			{"artifact inheritance opt-out", valid + "artifacts: {path: proof, type: docker_image, version: {inherit_application_version: false}}", ""},
			{"literal artifact template", valid + "artifacts: {path: proof, version: {template: '2026.01'}}", ""},
			{"application literal", valid + appVersion, ""},
			{"application file", valid + "pipeline: {application_version: {file: version/VERSION}}", ""},
			{"application template", valid + "pipeline: {application_version: {template: '1.2.{build_number}'}}", ""},
			{"artifact release", valid + "artifacts: {name: proof, path: proof.txt}\npipeline: {application_version: {value: '1.2.3'}, release: {artifacts: [proof], images: [], auto_channel: latest}}", ""},
			{"ordinary image without version", imagePipeline, ""},
			{"grouped image with explicitly empty platforms", version + "steps: [" + group + "{name: Image, image_build: {" + imageFields + ", platforms: []}}" + groupEnd + "]", ""},
			{"platform image with version", version + appVersion + "steps: [" + platformStep + "]", ""},
			{"grouped platform image in release", version + "pipeline: {application_version: {value: '1.2.3'}, release: {images: [Image]}}\nsteps: [" + group + platformStep + ", {name: Check, run: 'true'}" + groupEnd + "]", ""},
			{"image options and artifact input", version + "steps:\n- {name: Produce, run: 'true', artifacts: {path: proof.txt, name: proof, platform: linux/amd64}}\n- name: Image\n  timeout_seconds: 120\n  depends_on: [Produce]\n  image_build: {context: service, dockerfile: service/Dockerfile, image: project/service, target: final-stage, build_args: {MODE: '1'}, artifacts: [{name: proof, destination: in/proof.txt, platform: linux/amd64}]}", ""},
		}},
		{"both reject", true, []fixture{
			{"malformed YAML", "version: [", "yaml:"},
			{"second document", valid + "---\n" + valid, "exactly one YAML document"},
			{"malformed second document", valid + "---\nsteps: [", "invalid trailing YAML"},
			{"duplicate key", valid + "version: 1", "already defined"},
			{"missing version", command, "unsupported version"},
			{"unsupported version", "version: 2\n" + command, "unsupported version"},
			{"missing steps", version, "at least one step"},
			{"empty steps", version + "steps: []", "at least one step"},
			{"unexpected root key", valid + "unknown: true", "field unknown not found"},
			{"unexpected metadata key", valid + "pipeline: {env: {A: '1'}}", "field env not found"},
			{"unexpected step key", version + "steps: [{name: Check, run: 'true', shell: bash}]", "field shell not found"},
			{"missing name", version + "steps: [{run: 'true'}]", "step name is required"},
			{"missing execution kind", version + "steps: [{name: Check}]", "run command is required"},
			{"blank command", version + "steps: [{name: Check, command: ' '}]", "run command is required"},
			{"group requires name", version + "steps: [{group: {steps: [{name: Check, run: 'true'}]}}]", "group name is required"},
			{"group requires children", version + "steps: [{group: {name: Parallel, steps: []}}]", "group must contain at least one step"},
			{"group nesting", version + "steps: [" + group + "{group: {name: Nested, steps: []}}" + groupEnd + "]", "nested groups are not allowed"},
			{"group with command", version + "steps: [{run: 'true', group: {name: Parallel, steps: [{name: Check, run: 'true'}]}}]", "group wrapper must not set run"},
			{"image with alias", version + "steps: [{name: Image, command: 'true', image_build: {" + imageFields + "}}]", "exactly one execution kind"},
			{"image with execution image", version + "steps: [{name: Image, image: alpine, image_build: {" + imageFields + "}}]", "must not set container image"},
			{"image missing context", version + "steps: [{name: Image, image_build: {dockerfile: Dockerfile, image: service}}]", "context"},
			{"image missing dockerfile", version + "steps: [{name: Image, image_build: {context: '.', image: service}}]", "dockerfile"},
			{"image missing image name", version + "steps: [{name: Image, image_build: {context: '.', dockerfile: Dockerfile}}]", "image_build.image: is required"},
			{"absolute image context", version + "steps: [{name: Image, image_build: {context: /app, dockerfile: /app/Dockerfile, image: service}}]", "normalized repository-relative path"},
			{"unnormalized image dockerfile", version + "steps: [{name: Image, image_build: {context: '.', dockerfile: service/../Dockerfile, image: service}}]", "normalized repository-relative path"},
			{"tagged logical image", version + "steps: [{name: Image, image_build: {context: '.', dockerfile: Dockerfile, image: 'service:latest'}}]", "relative logical image name"},
			{"bad image target", version + "steps: [{name: Image, image_build: {" + imageFields + ", target: 'Build stage'}}]", "valid Docker stage name"},
			{"bad platform", version + appVersion + "steps: [{name: Image, image_build: {" + imageFields + ", platforms: [linux/386]}}]", "image platforms must be unique"},
			{"duplicate grouped platform", version + appVersion + "steps: [" + group + "{name: Image, image_build: {" + imageFields + ", platforms: [linux/amd64, linux/amd64]}}" + groupEnd + "]", "image platforms must be unique"},
			{"bad build argument key", version + "steps: [{name: Image, image_build: {" + imageFields + ", build_args: {A-B: enabled}}}]", "invalid build argument"},
			{"bad image input path", version + "steps: [{name: Image, image_build: {" + imageFields + ", artifacts: [{name: proof, destination: '../proof'}]}}]", "normalized build-context-relative path"},
			{"bad image input platform", version + "steps: [{name: Image, image_build: {" + imageFields + ", artifacts: [{name: proof, destination: proof, platform: amd64}]}}]", "must be an os/arch platform"},
			{"zero timeout", version + "steps: [{name: Check, run: 'true', timeout_seconds: 0}]", "must be > 0"},
			{"bad environment key", valid + "env: {BAD-KEY: enabled}", "invalid env key"},
			{"bad working directory", version + "steps: [{name: Check, run: 'true', working_dir: /root}]", "must be a relative path"},
			{"bad resource profile", version + "steps: [{name: Check, run: 'true', resource_profile: bad--name}]", "expected a named resource profile"},
			{"cache missing preset", valid + "pipeline: {cache: {policy: pull}}", "preset is required"},
			{"unknown cache preset", valid + "pipeline: {cache: {preset: custom}}", "unknown cache preset"},
			{"unknown cache policy", valid + "pipeline: {cache: {preset: go, policy: none}}", "policy must be one of"},
			{"wrong cache component", valid + "pipeline: {cache: {preset: node, components: {go-build: pull}}}", "unknown cache component"},
			{"unknown component policy", valid + "pipeline: {cache: {preset: python-uv, components: {python-uv: none}}}", "policy must be one of"},
			{"unknown artifact field", valid + "artifacts: {path: dist/file, label: proof}", "unknown artifact fields"},
			{"unknown version field", version + "steps: [{name: Check, run: 'true', artifacts: {path: proof, version: {template: '1', label: next}}}]", "unknown artifact version fields"},
			{"artifact missing path", valid + "artifacts: {name: proof}", "artifact path is required"},
			{"unknown artifact type", valid + "artifacts: {path: proof, type: custom}", "unsupported artifact type"},
			{"blank artifact type", valid + "artifacts: {path: proof, type: ''}", "unsupported artifact type"},
			{"artifact traversal", valid + "artifacts: {path: x/../proof}", "must stay within workspace"},
			{"named root glob", valid + "artifacts: {paths: [{path: 'dist/*.zip', name: proof}]}", "requires an exact path"},
			{"wrapper siblings", valid + "artifacts: {paths: [proof], type: generic}", "paths must be the only property"},
			{"nested wrapper", valid + "artifacts: {paths: {paths: [proof]}}", "cannot be nested"},
			{"wrapper in list", version + "steps: [{name: Check, run: 'true', artifacts: [{paths: [proof]}]}]", "cannot be nested"},
			{"empty artifact version", valid + "artifacts: {path: proof, version: {}}", "template or channel is required"},
			{"channel without template", valid + "artifacts: {path: proof, version: {channel: next}}", "channel requires a template"},
			{"explicit inheritance enabled", valid + "artifacts: {path: proof, version: {inherit_application_version: true}}", "must be false"},
			{"inheritance opt-out with template", valid + "artifacts: {path: proof, version: {template: '{build_number}', inherit_application_version: false}}", "cannot be combined with template"},
			{"unknown version token", valid + "artifacts: {path: proof, version: {template: '{branch}'}}", "is not supported"},
			{"doubled braces", valid + "pipeline: {application_version: {template: '1.2.{{build_number}}'}}", "malformed placeholders"},
			{"unmatched brace", valid + "artifacts: {path: proof, version: {template: '{git_ref'}}", "malformed placeholders"},
			{"empty application version", valid + "pipeline: {application_version: {}}", "exactly one of value, template, or file"},
			{"multiple application sources", valid + "pipeline: {application_version: {value: '1.2.3', file: VERSION}}", "exactly one of value, template, or file"},
			{"application value with build metadata", valid + "pipeline: {application_version: {value: '1.2.3+meta'}}", "SemVer without build metadata"},
			{"application file parent traversal", valid + "pipeline: {application_version: {file: ../VERSION}}", "must not traverse parent directories"},
			{"release without version", imagePipeline + "pipeline: {release: {images: [Image]}}", "requires pipeline.application_version"},
			{"release without outputs", valid + "pipeline: {application_version: {value: '1.2.3'}, release: {artifacts: [], images: []}}", "must declare at least one artifact or image"},
			{"release unsupported channel", imagePipeline + "pipeline: {application_version: {value: '1.2.3'}, release: {images: [Image], auto_channel: stable}}", "only latest may advance automatically"},
			{"duplicate release image", imagePipeline + "pipeline: {application_version: {value: '1.2.3'}, release: {images: [Image, Image]}}", "duplicate release image"},
		}},
		{"schema only rejects", true, []fixture{
			{"both aliases", version + "steps: [{name: Check, run: 'true', command: 'false'}]", ""},
			{"coerced command scalar", version + "steps: [{name: Check, run: true}]", ""},
			{"coerced environment scalar", valid + "env: {COUNT: 42}", ""},
			{"coerced artifact path", valid + "artifacts: 42", ""},
			{"coerced build argument", version + "steps: [{name: Image, image_build: {" + imageFields + ", build_args: {COUNT: 42}}}]", ""},
			{"null cache", version + "steps: [{name: Check, run: 'true', cache: null}]", ""},
			{"null artifacts", valid + "artifacts: null", ""},
			{"null dependencies", version + "steps: [{name: Check, run: 'true', depends_on: null}]", ""},
			{"blank application source beside a value", valid + "pipeline: {application_version: {value: '1.2.3', file: ''}}", ""},
			{"noncanonical preset case", valid + "pipeline: {cache: {preset: GO}}", ""},
			{"noncanonical policy case", valid + "pipeline: {cache: {preset: go, policy: PULL}}", ""},
			{"empty component policy", valid + "pipeline: {cache: {preset: go, components: {go-build: ''}}}", ""},
			{"blank optional step image", version + "steps: [{name: Check, run: 'true', image: ''}]", ""},
			{"ineffective image env", version + "steps: [{name: Image, env: {MODE: test}, image_build: {" + imageFields + "}}]", ""},
			{"ineffective image working dir", version + "steps: [{name: Image, working_dir: src, image_build: {" + imageFields + "}}]", ""},
			{"ineffective image run", version + "steps: [{name: Image, run: '', image_build: {" + imageFields + "}}]", ""},
			{"ineffective image outputs", version + "steps: [{name: Image, artifacts: proof, image_build: {" + imageFields + "}}]", ""},
			{"ineffective image cache", version + "steps: [{name: Image, cache: {preset: go}, image_build: {" + imageFields + "}}]", ""},
			{"ineffective group env", version + "steps: [{env: {}, group: {name: Parallel, steps: [{name: Check, run: 'true'}]}}]", ""},
			{"ineffective group artifacts", version + "steps: [{artifacts: [], group: {name: Parallel, steps: [{name: Check, run: 'true'}]}}]", ""},
			{"ineffective group command", version + "steps: [{command: '', group: {name: Parallel, steps: [{name: Check, run: 'true'}]}}]", ""},
			{"output platform is canonical os/arch", valid + "artifacts: {path: proof, platform: amd64}", ""},
			{"channel label contains a control character", valid + "artifacts: {path: proof, version: {template: '1', channel: \"bad\\nlabel\"}}", ""},
			{"platform build missing application version", version + "steps: [" + platformStep + "]", ""},
			{"grouped platform build missing application version", version + "steps: [" + group + platformStep + groupEnd + "]", ""},
		}},
		{"Coyote only rejects", false, []fixture{
			{"normalized name uniqueness", version + "steps: [{name: Check, run: 'true'}, {name: ' check ', run: 'true'}]", "duplicate step name"},
			{"unknown dependency", version + "steps: [{name: Check, run: 'true', depends_on: [Missing]}]", "unknown dependency"},
			{"dependency cycle", version + "steps: [{name: First, run: 'true', depends_on: [Second]}, {name: Second, run: 'true'}]", "cycle"},
			{"dockerfile outside context", version + "steps: [{name: Image, image_build: {context: src, dockerfile: other/Dockerfile, image: service}}]", "must resolve within image_build.context"},
			{"unknown release artifact", valid + "pipeline: {application_version: {value: '1.2.3'}, release: {artifacts: [missing]}}", "must reference a named top-level artifact"},
			{"release image references command", valid + "pipeline: {application_version: {value: '1.2.3'}, release: {images: [Check]}}", "must reference an image_build step"},
		}},
	} {
		t.Run(category.name, func(t *testing.T) {
			for _, test := range category.fixtures {
				t.Run(test.name, func(t *testing.T) {
					checkPipelineSchemaParity(t, schema, test.yaml, category.schemaRejects, test.coyoteProblem)
				})
			}
		})
	}
}
