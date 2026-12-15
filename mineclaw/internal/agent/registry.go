package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"mineclaw/internal/config"
	"mineclaw/internal/llm"
	"mineclaw/internal/skills"
)

// Registry aggregates core Go tools and dynamically installed skill tools.
type Registry struct {
	mu      sync.RWMutex
	core    map[string]config.ToolSpec
	skillMg *skills.Manager
}

// NewRegistry creates a new Tool Registry.
func NewRegistry(skillMgr *skills.Manager) *Registry {
	return &Registry{
		core:    make(map[string]config.ToolSpec),
		skillMg: skillMgr,
	}
}

// Register adds one or more core ToolSpecs.
func (r *Registry) Register(specs ...config.ToolSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range specs {
		r.core[s.Definition.Function.Name] = s
	}
}

// LLMTools returns all OpenAI-compatible tool definitions (core + enabled skills).
func (r *Registry) LLMTools(ctx context.Context) []llm.Tool {
	r.mu.RLock()
	out := make([]llm.Tool, 0, len(r.core)+16)
	seen := make(map[string]bool, len(r.core))
	for name, spec := range r.core {
		out = append(out, spec.Definition)
		seen[name] = true
	}
	r.mu.RUnlock()

	if r.skillMg != nil {
		for _, t := range r.skillMg.ActiveToolDefinitions() {
			if !seen[t.Function.Name] {
				out = append(out, t)
				seen[t.Function.Name] = true
			}
		}
	}
	return out
}

// Execute invokes a tool by name (core first, then skill tool) and returns a JSON-serialized string result.
func (r *Registry) Execute(ctx context.Context, userID int64, isAdmin bool, name, argsJSON string) (string, error) {
	args := map[string]any{}
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return fmt.Sprintf(`{"error": "invalid JSON arguments: %s"}`, err.Error()), nil
		}
	}

	r.mu.RLock()
	spec, ok := r.core[name]
	r.mu.RUnlock()

	if ok {
		res, err := spec.Execute(ctx, userID, isAdmin, args)
		if err != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			return string(b), err
		}
		b, _ := json.Marshal(res)
		return string(b), nil
	}

	if r.skillMg != nil {
		res, found, err := r.skillMg.ExecuteTool(ctx, userID, name, args)
		if found {
			if err != nil {
				b, _ := json.Marshal(map[string]any{"error": err.Error()})
				return string(b), err
			}
			b, _ := json.Marshal(res)
			return string(b), nil
		}
	}

	err := fmt.Errorf("unknown tool %q", name)
	b, _ := json.Marshal(map[string]any{"error": err.Error()})
	return string(b), err
}
