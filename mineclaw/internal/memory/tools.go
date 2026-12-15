package memory

import (
	"context"
	"fmt"

	"mineclaw/internal/config"
	"mineclaw/internal/llm"
)

// Tools returns agent tools: memory_save, memory_search, memory_list, memory_delete, memory_pin.
func (s *Store) Tools() []config.ToolSpec {
	return []config.ToolSpec{
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "memory_save",
					Description: "Save or update a long-term memory for the current user (preferences, facts, ongoing projects, ticket details).",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"category":   map[string]any{"type": "string", "enum": []string{"profile", "fact", "project", "episodic"}},
							"key":        map[string]any{"type": "string", "description": "Optional unique key to update/deduplicate an existing memory"},
							"content":    map[string]any{"type": "string", "description": "The memory text to remember"},
							"tags":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"importance": map[string]any{"type": "integer", "minimum": 1, "maximum": 10},
							"pinned":     map[string]any{"type": "boolean"},
						},
						"required": []string{"content"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, _ bool, args map[string]any) (any, error) {
				content, _ := args["content"].(string)
				category, _ := args["category"].(string)
				key, _ := args["key"].(string)
				pinned, _ := args["pinned"].(bool)
				imp := 5
				if f, ok := args["importance"].(float64); ok {
					imp = int(f)
				}
				var tags []string
				if rawTags, ok := args["tags"].([]any); ok {
					for _, t := range rawTags {
						if ts, ok := t.(string); ok && ts != "" {
							tags = append(tags, ts)
						}
					}
				}
				return s.Upsert(ctx, Memory{
					UserID:     userID,
					Category:   category,
					Key:        key,
					Content:    content,
					Tags:       tags,
					Importance: imp,
					Pinned:     pinned,
				})
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "memory_search",
					Description: "Search the current user's long-term memories by keyword.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"query": map[string]any{"type": "string"},
							"limit": map[string]any{"type": "integer"},
						},
						"required": []string{"query"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, _ bool, args map[string]any) (any, error) {
				q, _ := args["query"].(string)
				limit := 8
				if f, ok := args["limit"].(float64); ok && f > 0 {
					limit = int(f)
				}
				items, err := s.Search(ctx, userID, q, limit)
				if err != nil {
					return nil, err
				}
				return map[string]any{"memories": items}, nil
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "memory_list",
					Description: "List saved memories for the current user.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"category": map[string]any{"type": "string"},
							"limit":    map[string]any{"type": "integer"},
						},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, _ bool, args map[string]any) (any, error) {
				cat, _ := args["category"].(string)
				limit := 30
				if f, ok := args["limit"].(float64); ok && f > 0 {
					limit = int(f)
				}
				items, err := s.List(ctx, userID, cat, limit)
				if err != nil {
					return nil, err
				}
				return map[string]any{"memories": items}, nil
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "memory_delete",
					Description: "Delete a saved memory by ID.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id": map[string]any{"type": "string"},
						},
						"required": []string{"id"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, _ bool, args map[string]any) (any, error) {
				id, _ := args["id"].(string)
				if id == "" {
					return nil, fmt.Errorf("id is required")
				}
				if err := s.Delete(ctx, userID, id); err != nil {
					return nil, err
				}
				return map[string]any{"deleted": true, "id": id}, nil
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "memory_pin",
					Description: "Pin or unpin a memory so it is always included in context.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":     map[string]any{"type": "string"},
							"pinned": map[string]any{"type": "boolean"},
						},
						"required": []string{"id", "pinned"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, _ bool, args map[string]any) (any, error) {
				id, _ := args["id"].(string)
				pinned, _ := args["pinned"].(bool)
				if err := s.SetPinned(ctx, userID, id, pinned); err != nil {
					return nil, err
				}
				return map[string]any{"ok": true, "id": id, "pinned": pinned}, nil
			},
		},
	}
}
