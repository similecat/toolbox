package builtins

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"mineclaw/internal/skills"
)

// RegisterFiles registers workspace-scoped file_read, file_write, file_list tools.
func RegisterFiles(mgr *skills.Manager, dataDir string) error {
	manifest := skills.Manifest{
		Name:        "files",
		Version:     "1.0.0",
		Description: "Read, write, and list files strictly inside the user's private workspace.",
		Runtime:     "builtin",
		Permissions: skills.Permissions{Filesystem: "workspace_only", TimeoutSec: 30},
		Tools: []skills.ToolManifest{
			{
				Name:        "file_read",
				Description: "Read a UTF-8 text file from the user's workspace.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string", "description": "Relative path within workspace"},
					},
					"required": []string{"path"},
				},
			},
			{
				Name:        "file_write",
				Description: "Write UTF-8 text content to a file inside the user's workspace.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":    map[string]any{"type": "string"},
						"content": map[string]any{"type": "string"},
					},
					"required": []string{"path", "content"},
				},
			},
			{
				Name:        "file_list",
				Description: "List files inside a directory in the user's workspace.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string", "description": "Optional subdirectory (default '.')"},
					},
				},
			},
		},
	}

	execs := map[string]skills.BuiltinExecutor{
		"file_read": func(_ context.Context, userID int64, args map[string]any) (any, error) {
			rel, _ := args["path"].(string)
			full, err := skills.SafeWorkspacePath(dataDir, userID, rel)
			if err != nil {
				return nil, err
			}
			b, err := os.ReadFile(full)
			if err != nil {
				return nil, err
			}
			const maxRead = 512 * 1024
			truncated := false
			if len(b) > maxRead {
				b = b[:maxRead]
				truncated = true
			}
			return map[string]any{"path": rel, "content": string(b), "truncated": truncated}, nil
		},
		"file_write": func(_ context.Context, userID int64, args map[string]any) (any, error) {
			rel, _ := args["path"].(string)
			content, _ := args["content"].(string)
			full, err := skills.SafeWorkspacePath(dataDir, userID, rel)
			if err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "path": rel, "bytes": len(content)}, nil
		},
		"file_list": func(_ context.Context, userID int64, args map[string]any) (any, error) {
			rel, _ := args["path"].(string)
			if rel == "" {
				rel = "."
			}
			full, err := skills.SafeWorkspacePath(dataDir, userID, rel)
			if err != nil {
				return nil, err
			}
			entries, err := os.ReadDir(full)
			if err != nil {
				return nil, fmt.Errorf("file_list: %w", err)
			}
			items := make([]map[string]any, 0, len(entries))
			for _, e := range entries {
				info, _ := e.Info()
				size := int64(0)
				if info != nil {
					size = info.Size()
				}
				items = append(items, map[string]any{
					"name":   e.Name(),
					"is_dir": e.IsDir(),
					"size":   size,
				})
			}
			return map[string]any{"path": rel, "entries": items}, nil
		},
	}
	return mgr.RegisterBuiltin(manifest, execs)
}
