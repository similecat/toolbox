package skills

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var skillNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var toolNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// Permissions defines sandboxing limits for a skill.
type Permissions struct {
	Network    bool   `yaml:"network" json:"network"`
	Filesystem string `yaml:"filesystem" json:"filesystem"` // none, workspace_only
	TimeoutSec int    `yaml:"timeout_sec" json:"timeout_sec"`
}

// ConfigField describes a skill-specific configuration parameter.
type ConfigField struct {
	Key      string `yaml:"key" json:"key"`
	Secret   bool   `yaml:"secret" json:"secret"`
	Required bool   `yaml:"required" json:"required"`
}

// ToolManifest describes a single tool exposed by a skill.
type ToolManifest struct {
	Name        string         `yaml:"name" json:"name"`
	Description string         `yaml:"description" json:"description"`
	Parameters  map[string]any `yaml:"parameters" json:"parameters"`
}

// Manifest is the parsed representation of skill.yaml.
type Manifest struct {
	Name         string         `yaml:"name" json:"name"`
	Version      string         `yaml:"version" json:"version"`
	Description  string         `yaml:"description" json:"description"`
	Runtime      string         `yaml:"runtime" json:"runtime"` // builtin, executable, python, node, http
	Entrypoint   string         `yaml:"entrypoint" json:"entrypoint"`
	Permissions  Permissions    `yaml:"permissions" json:"permissions"`
	ConfigSchema []ConfigField  `yaml:"config_schema" json:"config_schema"`
	Tools        []ToolManifest `yaml:"tools" json:"tools"`
	Instructions string         `yaml:"-" json:"instructions,omitempty"` // loaded from optional SKILL.md
}

// LoadManifest reads and validates skill.yaml (and optional SKILL.md) from dir.
func LoadManifest(dir string) (*Manifest, error) {
	yamlPath := filepath.Join(dir, "skill.yaml")
	raw, err := os.ReadFile(yamlPath)
	if err != nil {
		return nil, fmt.Errorf("skills: missing or unreadable skill.yaml: %w", err)
	}
	var m Manifest
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("skills: invalid skill.yaml: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if md, err := os.ReadFile(filepath.Join(dir, "SKILL.md")); err == nil {
		m.Instructions = strings.TrimSpace(string(md))
	}
	return &m, nil
}

// Validate checks manifest fields and tool parameter schemas.
func (m *Manifest) Validate() error {
	m.Name = strings.ToLower(strings.TrimSpace(m.Name))
	if !skillNameRe.MatchString(m.Name) {
		return fmt.Errorf("skills: invalid skill name %q", m.Name)
	}
	if strings.TrimSpace(m.Version) == "" {
		return errors.New("skills: version is required")
	}
	switch strings.ToLower(strings.TrimSpace(m.Runtime)) {
	case "builtin", "executable", "python", "node", "http":
		m.Runtime = strings.ToLower(strings.TrimSpace(m.Runtime))
	default:
		return fmt.Errorf("skills: unsupported runtime %q", m.Runtime)
	}
	if m.Runtime != "builtin" && strings.TrimSpace(m.Entrypoint) == "" {
		return fmt.Errorf("skills: entrypoint is required for runtime %q", m.Runtime)
	}
	if m.Permissions.TimeoutSec <= 0 {
		m.Permissions.TimeoutSec = 60
	}
	if m.Permissions.TimeoutSec > 600 {
		m.Permissions.TimeoutSec = 600
	}
	if m.Permissions.Filesystem == "" {
		m.Permissions.Filesystem = "workspace_only"
	}
	if len(m.Tools) == 0 {
		return errors.New("skills: manifest must declare at least one tool")
	}
	seen := map[string]bool{}
	for i := range m.Tools {
		t := &m.Tools[i]
		if !toolNameRe.MatchString(t.Name) {
			return fmt.Errorf("skills: invalid tool name %q", t.Name)
		}
		if seen[t.Name] {
			return fmt.Errorf("skills: duplicate tool name %q in manifest", t.Name)
		}
		seen[t.Name] = true
		if t.Parameters == nil {
			t.Parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		if typ, _ := t.Parameters["type"].(string); typ != "object" {
			return fmt.Errorf("skills: tool %q parameters.type must be 'object'", t.Name)
		}
	}
	return nil
}
