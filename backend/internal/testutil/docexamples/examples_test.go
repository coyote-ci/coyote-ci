package docexamples

import (
	"strings"
	"testing"
	"testing/fstest"
)

const pipelineBody = "version: 1\nsteps: [{name: Check, run: 'true'}]\n"

func fenced(info, body string) string {
	return "```" + info + "\n" + body + "```\n"
}

func TestDiscoverAndFind(t *testing.T) {
	chapter := "# Renamed heading\n\n" + fenced("text", "not an example\n") +
		"  ~~~~yml coyote-example=renamed\n  version: 1\n  steps: []\n  ~~~~\n" +
		fenced(`yaml coyote-example=fragment coyote-kind=fragment coyote-reason="Only the step settings"`, "steps: []\n") +
		fenced(`yaml coyote-example=bad coyote-kind=invalid coyote-expect="unsupported version"`, "version: 2\n") +
		fenced("yaml coyote-example=compose coyote-kind=non-pipeline", "services: {}\n")
	root := fstest.MapFS{
		"README.md":                {Data: []byte(fenced("yaml coyote-example=first", pipelineBody))},
		"docs/guides/new.md":       {Data: []byte(strings.ReplaceAll(chapter, "\n", "\r\n"))},
		"docs/contributing/dev.md": {Data: []byte(fenced("yaml", pipelineBody))},
		"docs/ai-context/map.md":   {Data: []byte(fenced("yaml", pipelineBody))},
		"docs/design/internal.md":  {Data: []byte(fenced("yaml", pipelineBody))},
		"docs/frontend-design.md":  {Data: []byte(fenced("yaml", pipelineBody))},
		"docs/kind-smoke.md":       {Data: []byte(fenced("yaml", pipelineBody))},
		"backend/INTERNAL.md":      {Data: []byte(fenced("yaml", pipelineBody))},
		"website/src/docs/page.md": {Data: []byte(fenced("yaml", pipelineBody))},
	}
	examples, err := Discover(root)
	if err != nil || len(examples) != 5 {
		t.Fatalf("Discover = %v, %v", examples, err)
	}
	found, findErr := Find(root, "docs/guides/new.md", "renamed")
	if findErr != nil || found.Line != 6 || found.YAML != "version: 1\nsteps: []\n" {
		t.Fatalf("Find = %+v, %v", found, findErr)
	}
	if _, findErr = Find(root, "docs/guides/new.md", "bad"); findErr == nil {
		t.Fatal("Find should only return complete examples")
	}
}

func TestDiscoveryErrors(t *testing.T) {
	for _, test := range []struct{ name, block, want string }{
		{"missing marker", fenced("yaml", "unrelated: true\n"), "(unclassified): unclassified"},
		{"no language", fenced("", pipelineBody), "(unclassified): unclassified"},
		{"wrong language and broken YAML", fenced("text", "steps: [\n"), "(unclassified): unclassified"},
		{"flow mapping", fenced("text", "{version: 1, steps: []}\n"), "(unclassified): unclassified"},
		{"marker on wrong language", fenced("json coyote-example=bad", pipelineBody), "requires a YAML fence"},
		{"duplicate marker", fenced("yaml coyote-example=same coyote-example=other", pipelineBody), "same: duplicate coyote-example"},
		{"unknown marker", fenced("yaml coyote-example=bad coyote-type=complete", pipelineBody), "bad: unknown coyote-type"},
		{"bad ID", fenced("yaml coyote-example=Bad_ID", pipelineBody), "requires a lowercase"},
		{"missing fragment reason", fenced("yaml coyote-example=bad coyote-kind=fragment", pipelineBody), "bad: fragment requires coyote-reason"},
		{"missing invalid diagnostic", fenced("yaml coyote-example=bad coyote-kind=invalid", pipelineBody), "bad: invalid example requires coyote-expect"},
		{"broken metadata quotes", fenced(`yaml coyote-example=bad coyote-reason="unfinished`, pipelineBody), "bad: malformed coyote metadata"},
		{"backtick in metadata", fenced("yaml coyote-example=bad coyote-kind=fragment coyote-reason=\"use `steps`\"", pipelineBody), "bad: backtick fence metadata cannot contain backticks"},
		{"bad closing fence", "````yaml coyote-example=bad\n" + pipelineBody + "```\n", "bad: unclosed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := fstest.MapFS{"docs/page.md": {Data: []byte("# Page\n\n" + test.block)}}
			_, err := Discover(root)
			if err == nil || !strings.Contains(err.Error(), "docs/page.md:3:") || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Discover error = %v, want location and %q", err, test.want)
			}
		})
	}
	t.Run("duplicate across pages", func(t *testing.T) {
		block := []byte(fenced("yaml coyote-example=same", pipelineBody))
		root := fstest.MapFS{"README.md": {Data: block}, "docs/page.md": {Data: block}}
		_, err := Discover(root)
		if err == nil || !strings.Contains(err.Error(), "docs/page.md:1: same: duplicate example ID (first at README.md:1: same)") {
			t.Fatalf("Discover duplicate = %v", err)
		}
	})
	t.Run("empty discovery", func(t *testing.T) {
		root := fstest.MapFS{"README.md": {Data: []byte(fenced("yaml coyote-example=settings coyote-kind=non-pipeline", "services: {}\n"))}}
		_, err := Discover(root)
		if err == nil || !strings.Contains(err.Error(), "no complete pipeline documentation examples") {
			t.Fatalf("Discover empty = %v", err)
		}
	})
}
