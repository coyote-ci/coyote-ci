package pipeline

import (
	"fmt"
	"maps"
	"slices"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
	"gopkg.in/yaml.v3"
)

// PipelineFile is the top-level YAML-facing schema for a .coyote/pipeline.yml file.
// This type is used only for parsing; the rest of the system works with ResolvedPipeline.
type PipelineFile struct {
	Version   int               `yaml:"version"`
	Pipeline  PipelineMeta      `yaml:"pipeline"`
	Env       map[string]string `yaml:"env"`
	Steps     []StepDef         `yaml:"steps"`
	Artifacts ArtifactDef       `yaml:"artifacts"`
}

// PipelineMeta holds optional pipeline-level metadata from the YAML.
type PipelineMeta struct {
	Name               string                 `yaml:"name"`
	Image              string                 `yaml:"image"`
	Cache              *CacheDef              `yaml:"cache,omitempty"`
	ApplicationVersion *ApplicationVersionDef `yaml:"application_version,omitempty"`
	Release            *ReleaseDef            `yaml:"release,omitempty"`
}

type ApplicationVersionDef struct {
	Value    string `yaml:"value,omitempty"`
	Template string `yaml:"template,omitempty"`
	File     string `yaml:"file,omitempty"`
}

// ReleaseDef declares the immutable outputs that must publish before an
// application version can advance a generic application channel.
type ReleaseDef struct {
	Artifacts   []string `yaml:"artifacts,omitempty"`
	Images      []string `yaml:"images,omitempty"`
	AutoChannel string   `yaml:"auto_channel,omitempty"`
}

// StepDef is the YAML-facing definition for a single step.
type StepDef struct {
	ResourceProfile yaml.Node         `yaml:"resource_profile,omitempty"`
	Group           *StepGroupDef     `yaml:"group,omitempty"`
	Name            string            `yaml:"name"`
	DependsOn       *[]string         `yaml:"depends_on,omitempty"`
	Image           string            `yaml:"image,omitempty"`
	ImageBuild      *ImageBuildDef    `yaml:"image_build,omitempty"`
	Run             string            `yaml:"run"`
	Command         string            `yaml:"command,omitempty"`
	TimeoutSeconds  *int              `yaml:"timeout_seconds"`
	WorkingDir      string            `yaml:"working_dir"`
	Env             map[string]string `yaml:"env"`
	Artifacts       ArtifactDef       `yaml:"artifacts,omitempty"`
	Cache           *CacheDef         `yaml:"cache,omitempty"`
}

type ImageBuildDef struct {
	Context    string                       `yaml:"context"`
	Dockerfile string                       `yaml:"dockerfile"`
	Target     string                       `yaml:"target,omitempty"`
	Platforms  []string                     `yaml:"platforms,omitempty"`
	BuildArgs  map[string]string            `yaml:"build_args,omitempty"`
	Image      string                       `yaml:"image"`
	Artifacts  []ImageBuildArtifactInputDef `yaml:"artifacts,omitempty"`
}

type ImageBuildArtifactInputDef struct {
	Name        string `yaml:"name"`
	Destination string `yaml:"destination"`
	Platform    string `yaml:"platform,omitempty"`
}

type StepGroupDef struct {
	Name  string    `yaml:"name"`
	Steps []StepDef `yaml:"steps"`
}

type CacheDef struct {
	Preset     string            `yaml:"preset,omitempty"`
	Policy     string            `yaml:"policy,omitempty"`
	Components map[string]string `yaml:"components,omitempty"`
}

// ArtifactDef holds optional build-level artifact path declarations.
type ArtifactDef struct {
	Paths        []string                     `yaml:"paths"`
	Declarations []domain.ArtifactDeclaration `yaml:"-"`
}

type artifactPathObject struct {
	Name     string               `yaml:"name,omitempty"`
	Path     string               `yaml:"path"`
	Type     *string              `yaml:"type,omitempty"`
	Platform string               `yaml:"platform,omitempty"`
	Version  *artifactVersionSpec `yaml:"version,omitempty"`
	Extra    map[string]yaml.Node `yaml:",inline"`
}

type artifactVersionSpec struct {
	Template                  string               `yaml:"template,omitempty"`
	Channel                   string               `yaml:"channel,omitempty"`
	InheritApplicationVersion *bool                `yaml:"inherit_application_version,omitempty"`
	Extra                     map[string]yaml.Node `yaml:",inline"`
}

// UnmarshalYAML supports ergonomic artifact declarations while normalizing
// into a single internal Paths representation.
//
// Supported forms:
//
//	artifacts:
//	  - dist/**
//	  - reports/*.xml
//
//	artifacts:
//	  - path: dist/**
//	  - path: reports/*.xml
//
//	artifacts:
//	  paths:
//	    - dist/**
//	    - reports/*.xml
func (d *ArtifactDef) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Kind == 0 {
		d.Paths = nil
		d.Declarations = nil
		return nil
	}

	declarations, err := parseArtifactDeclarationsNode(node)
	if err != nil {
		return fmt.Errorf("line %d: artifacts: %w", node.Line, err)
	}
	d.Declarations = declarations
	d.Paths = make([]string, 0, len(declarations))
	for _, declaration := range declarations {
		d.Paths = append(d.Paths, declaration.Path)
	}
	return nil
}

func parseArtifactDeclarationsNode(node *yaml.Node) ([]domain.ArtifactDeclaration, error) {
	if node.Kind == yaml.MappingNode {
		for idx := 0; idx+1 < len(node.Content); idx += 2 {
			if node.Content[idx].Value != "paths" {
				continue
			}
			if len(node.Content) != 2 {
				return nil, fmt.Errorf("paths must be the only property in an artifacts wrapper")
			}
			node = node.Content[idx+1]
			break
		}
	}
	if node.Kind != yaml.SequenceNode {
		declaration, err := parseArtifactDeclaration(node)
		if err != nil {
			return nil, err
		}
		return []domain.ArtifactDeclaration{declaration}, nil
	}
	declarations := make([]domain.ArtifactDeclaration, 0, len(node.Content))
	for idx, item := range node.Content {
		declaration, err := parseArtifactDeclaration(item)
		if err != nil {
			return nil, fmt.Errorf("entry %d: %w", idx, err)
		}
		declarations = append(declarations, declaration)
	}
	return declarations, nil
}

func parseArtifactDeclaration(node *yaml.Node) (domain.ArtifactDeclaration, error) {
	switch node.Kind {
	case yaml.ScalarNode:
		return domain.ArtifactDeclaration{Path: node.Value}, nil
	case yaml.MappingNode:
		var obj artifactPathObject
		if err := node.Decode(&obj); err != nil {
			return domain.ArtifactDeclaration{}, err
		}
		if _, nested := obj.Extra["paths"]; nested {
			return domain.ArtifactDeclaration{}, fmt.Errorf("paths wrapper is only allowed directly under artifacts and cannot be nested")
		}
		if len(obj.Extra) != 0 {
			return domain.ArtifactDeclaration{}, fmt.Errorf("unknown artifact fields: %q", slices.Sorted(maps.Keys(obj.Extra)))
		}
		declaration := domain.ArtifactDeclaration{Name: obj.Name, Path: obj.Path, Platform: obj.Platform}
		if obj.Type != nil {
			artifactType, ok := domain.ParseArtifactType(*obj.Type)
			if !ok {
				return domain.ArtifactDeclaration{}, fmt.Errorf("unsupported artifact type %q: use generic, npm_package, docker_image, or unknown, or omit type for inference", *obj.Type)
			}
			declaration.Type = artifactType
		}
		if obj.Version != nil {
			if len(obj.Version.Extra) != 0 {
				return domain.ArtifactDeclaration{}, fmt.Errorf("unknown artifact version fields: %q", slices.Sorted(maps.Keys(obj.Version.Extra)))
			}
			declaration.Version = &domain.ArtifactVersionDeclaration{
				Template:                  obj.Version.Template,
				Channel:                   obj.Version.Channel,
				InheritApplicationVersion: obj.Version.InheritApplicationVersion,
			}
		}
		return declaration, nil
	default:
		return domain.ArtifactDeclaration{}, fmt.Errorf("must be a string or object with path")
	}
}
