package docexamples

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Kind string

const (
	Complete    Kind = "complete"
	Fragment    Kind = "fragment"
	Invalid     Kind = "invalid"
	NonPipeline Kind = "non-pipeline"
)

type Example struct {
	Path   string
	Line   int
	ID     string
	Kind   Kind
	YAML   string
	Expect string
}

func (example Example) String() string {
	return fmt.Sprintf("%s:%d: %s", example.Path, example.Line, example.ID)
}

var (
	fenceLine   = regexp.MustCompile("^([ ]{0,3})(`{3,}|~{3,})(.*)$")
	markerToken = regexp.MustCompile(`^coyote-([a-z-]+)=("(?:[^"\\]|\\.)*"|[^\s"=]+)(?:\s+|$)`)
	validID     = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	pipelineKey = regexp.MustCompile(`(?m)^["']?(steps|pipeline)["']?\s*:`)
)

func Discover(root fs.FS) ([]Example, error) {
	var examples []Example
	seen := make(map[string]Example)
	err := fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if !publicDirectory(name) {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type().IsRegular() && publicMarkdown(name) {
			found, readErr := readExamples(root, name)
			if readErr != nil {
				return readErr
			}
			for _, example := range found {
				if previous, exists := seen[example.ID]; exists {
					return fmt.Errorf("%s: duplicate example ID (first at %s)", example, previous)
				}
				seen[example.ID] = example
				examples = append(examples, example)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, example := range examples {
		if example.Kind == Complete {
			return examples, nil
		}
	}
	return nil, fmt.Errorf("no complete pipeline documentation examples discovered")
}

func publicMarkdown(name string) bool {
	if name == "README.md" {
		return true
	}
	switch name {
	case "docs/architecture-guardrails.md", "docs/frontend-design.md":
		return false
	}
	switch path.Dir(name) {
	case ".", "backend", "deploy":
		return false
	}
	return path.Ext(name) == ".md" && !strings.Contains(path.Base(name), "smoke")
}

func publicDirectory(name string) bool {
	switch name {
	case ".", "backend", "deploy":
		return true
	}
	for _, excluded := range []string{"docs/ai-context", "docs/contributing", "docs/design", "docs/images"} {
		if name == excluded || strings.HasPrefix(name, excluded+"/") {
			return false
		}
	}
	for _, public := range []string{"docs", "backend/docs", "deploy/docs", "deploy/helm"} {
		if name == public || strings.HasPrefix(name, public+"/") {
			return true
		}
	}
	return false
}

func Find(root fs.FS, name, id string) (Example, error) {
	examples, err := readExamples(root, name)
	if err != nil {
		return Example{}, err
	}
	var found Example
	for _, example := range examples {
		if example.ID != id {
			continue
		}
		if found.ID != "" {
			return Example{}, fmt.Errorf("%s: duplicate example ID (first at %s)", example, found)
		}
		found = example
	}
	if found.Kind != Complete {
		return Example{}, fmt.Errorf("%s: missing complete example %q", name, id)
	}
	return found, nil
}

func readExamples(root fs.FS, name string) ([]Example, error) {
	data, err := fs.ReadFile(root, name)
	if err != nil {
		return nil, err
	}
	var examples []Example
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	for index := 0; index < len(lines); index++ {
		opening := fenceLine.FindStringSubmatch(lines[index])
		if opening == nil {
			continue
		}
		info := strings.Fields(opening[3])
		isYAML := len(info) > 0 && (strings.EqualFold(info[0], "yaml") || strings.EqualFold(info[0], "yml"))
		example := Example{Path: name, Line: index + 1, ID: "(unclassified)"}
		invalidBacktickInfo := opening[2][0] == '`' && strings.Contains(opening[3], "`")
		if strings.Contains(opening[3], "coyote-") {
			if !isYAML {
				return nil, fmt.Errorf("%s: coyote metadata requires a YAML fence", example)
			}
			if markerErr := example.readMarker(strings.TrimSpace(opening[3])[len(info[0]):]); markerErr != nil {
				return nil, fmt.Errorf("%s: %w", example, markerErr)
			}
			if invalidBacktickInfo {
				return nil, fmt.Errorf("%s: backtick fence metadata cannot contain backticks", example)
			}
		}
		if invalidBacktickInfo {
			continue
		}
		var body strings.Builder
		for index++; index < len(lines); index++ {
			closing := fenceLine.FindStringSubmatch(lines[index])
			if closing != nil && strings.HasPrefix(closing[2], opening[2]) && strings.TrimSpace(closing[3]) == "" {
				break
			}
			line := lines[index]
			for removed := 0; removed < len(opening[1]) && strings.HasPrefix(line, " "); removed++ {
				line = line[1:]
			}
			body.WriteString(line)
			body.WriteByte('\n')
		}
		example.YAML = body.String()
		if example.Kind == "" && !isYAML && !pipelineShaped(example.YAML) {
			continue
		}
		if index == len(lines) {
			return nil, fmt.Errorf("%s: unclosed YAML or pipeline fence", example)
		}
		if example.Kind == "" {
			return nil, fmt.Errorf("%s: unclassified YAML or pipeline-shaped fence; add YAML language and coyote-example metadata", example)
		}
		examples = append(examples, example)
	}
	return examples, nil
}

func (example *Example) readMarker(metadata string) error {
	fields := make(map[string]string)
	for remaining := strings.TrimSpace(metadata); remaining != ""; {
		match := markerToken.FindStringSubmatch(remaining)
		if match == nil {
			return fmt.Errorf("malformed coyote metadata near %q", remaining)
		}
		key, value := match[1], match[2]
		if _, exists := fields[key]; exists {
			return fmt.Errorf("duplicate coyote-%s marker", key)
		}
		if strings.HasPrefix(value, `"`) {
			decoded, err := strconv.Unquote(value)
			if err != nil {
				return fmt.Errorf("invalid coyote-%s value: %w", key, err)
			}
			value = decoded
		}
		switch key {
		case "example":
			example.ID = value
		case "kind", "reason", "expect":
		default:
			return fmt.Errorf("unknown coyote-%s marker", key)
		}
		fields[key] = value
		remaining = strings.TrimSpace(remaining[len(match[0]):])
	}
	if !validID.MatchString(fields["example"]) {
		return fmt.Errorf("coyote-example requires a lowercase, hyphenated ID")
	}
	example.Kind = Kind(fields["kind"])
	if _, explicit := fields["kind"]; !explicit {
		example.Kind = Complete
	}
	_, hasReason := fields["reason"]
	_, hasExpect := fields["expect"]
	switch example.Kind {
	case Complete, NonPipeline:
		if hasReason || hasExpect {
			return fmt.Errorf("%s examples cannot specify coyote-reason or coyote-expect", example.Kind)
		}
	case Fragment:
		if strings.TrimSpace(fields["reason"]) == "" || hasExpect {
			return fmt.Errorf("fragment requires coyote-reason and cannot specify coyote-expect")
		}
	case Invalid:
		example.Expect = fields["expect"]
		if strings.TrimSpace(example.Expect) == "" || hasReason {
			return fmt.Errorf("invalid example requires coyote-expect and cannot specify coyote-reason")
		}
	default:
		return fmt.Errorf("unknown coyote-kind %q", example.Kind)
	}
	return nil
}

func pipelineShaped(body string) bool {
	if pipelineKey.MatchString(body) {
		return true
	}
	var doc yaml.Node
	if yaml.Unmarshal([]byte(body), &doc) != nil || len(doc.Content) == 0 {
		return false
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return false
	}
	for index := 0; index < len(root.Content); index += 2 {
		if key := root.Content[index].Value; key == "steps" || key == "pipeline" {
			return true
		}
	}
	return false
}
