package config

import (
	"context"
	"fmt"

	"mineclaw/internal/llm"
)

// ToolSpec describes an agent tool exposed by a subsystem.
type ToolSpec struct {
	Definition llm.Tool
	Execute    func(ctx context.Context, userID int64, isAdmin bool, args map[string]any) (any, error)
}

// Tools returns the chat-driven configuration tools: config_get, config_set, config_list, config_reset.
func (m *Manager) Tools() []ToolSpec {
	return []ToolSpec{
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "config_get",
					Description: "Get a Mineclaw configuration value for the current user (secrets are masked).",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"key": map[string]any{"type": "string", "description": "Configuration key, e.g. user.timezone, user.email, llm.default_model, smtp.host"},
						},
						"required": []string{"key"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, _ bool, args map[string]any) (any, error) {
				key, _ := args["key"].(string)
				if key == "" {
					return nil, fmt.Errorf("key is required")
				}
				return m.GetMasked(ctx, userID, key)
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "config_set",
					Description: "Set a Mineclaw configuration value for the current user (e.g. user.email, user.timezone, llm.default_model, smtp.host, smtp.port, smtp.username, smtp.password, smtp.from, search.provider, search.api_key).",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"key":   map[string]any{"type": "string"},
							"value": map[string]any{"type": "string"},
						},
						"required": []string{"key", "value"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, isAdmin bool, args map[string]any) (any, error) {
				key, _ := args["key"].(string)
				val := fmt.Sprintf("%v", args["value"])
				if args["value"] == nil {
					val = ""
				}
				if err := m.Set(ctx, userID, key, val, false, isAdmin); err != nil {
					return nil, err
				}
				entry, err := m.GetMasked(ctx, userID, key)
				if err != nil {
					return nil, err
				}
				return map[string]any{"ok": true, "entry": entry}, nil
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "config_list",
					Description: "List all Mineclaw configuration settings for the current user (secret values are masked).",
					Parameters: map[string]any{
						"type":       "object",
						"properties": map[string]any{},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, _ bool, _ map[string]any) (any, error) {
				entries, err := m.ListMasked(ctx, userID)
				if err != nil {
					return nil, err
				}
				return map[string]any{"entries": entries}, nil
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "config_reset",
					Description: "Reset a user configuration override back to the global/default value.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"key": map[string]any{"type": "string"},
						},
						"required": []string{"key"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, isAdmin bool, args map[string]any) (any, error) {
				key, _ := args["key"].(string)
				if err := m.Reset(ctx, userID, key, false, isAdmin); err != nil {
					return nil, err
				}
				entry, err := m.GetMasked(ctx, userID, key)
				if err != nil {
					return nil, err
				}
				return map[string]any{"ok": true, "entry": entry}, nil
			},
		},
	}
}
