package builtins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"mineclaw/internal/artifacts"
	"mineclaw/internal/skills"
)

var slugRe = regexp.MustCompile(`[^a-z0-9_-]+`)

func sanitizeProjectSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugRe.ReplaceAllString(s, "_")
	s = strings.Trim(s, "_")
	if s == "" {
		return "novel"
	}
	return s
}

// RegisterNovelWriter registers novel_outline, novel_write_chapter, and novel_compile_markdown.
func RegisterNovelWriter(mgr *skills.Manager, artStore *artifacts.Store, dataDir string) error {
	manifest := skills.Manifest{
		Name:        "novel-writer",
		Version:     "1.0.0",
		Description: "Structured checkpointed multi-chapter novel authoring and Markdown compilation.",
		Runtime:     "builtin",
		Permissions: skills.Permissions{Filesystem: "workspace_only", TimeoutSec: 60},
		Tools: []skills.ToolManifest{
			{
				Name:        "novel_outline",
				Description: "Save the novel's title, premise, story bible, and chapter outline in the user's workspace.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"project":        map[string]any{"type": "string"},
						"title":          map[string]any{"type": "string"},
						"premise":        map[string]any{"type": "string"},
						"chapters_total": map[string]any{"type": "integer"},
						"outline":        map[string]any{"type": "string"},
					},
					"required": []string{"project", "title", "chapters_total", "outline"},
				},
			},
			{
				Name:        "novel_write_chapter",
				Description: "Save a single chapter's Markdown content to the novel workspace directory.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"project":        map[string]any{"type": "string"},
						"chapter_number": map[string]any{"type": "integer"},
						"chapter_title":  map[string]any{"type": "string"},
						"content":        map[string]any{"type": "string"},
					},
					"required": []string{"project", "chapter_number", "chapter_title", "content"},
				},
			},
			{
				Name:        "novel_compile_markdown",
				Description: "Compile all chapters 1..chapters_total in order with a Table of Contents into a single downloadable Markdown artifact.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"project":        map[string]any{"type": "string"},
						"title":          map[string]any{"type": "string"},
						"chapters_total": map[string]any{"type": "integer"},
					},
					"required": []string{"project", "chapters_total"},
				},
			},
		},
	}

	execs := map[string]skills.BuiltinExecutor{
		"novel_outline": func(_ context.Context, userID int64, args map[string]any) (any, error) {
			proj := sanitizeProjectSlug(fmt.Sprintf("%v", args["project"]))
			title, _ := args["title"].(string)
			premise, _ := args["premise"].(string)
			outline, _ := args["outline"].(string)
			total := intFromAny(args["chapters_total"])
			if total < 1 || total > 100 {
				return nil, errors.New("chapters_total must be between 1 and 100")
			}
			dir, err := skills.SafeWorkspacePath(dataDir, userID, filepath.Join("novels", proj))
			if err != nil {
				return nil, err
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			meta, _ := json.MarshalIndent(map[string]any{
				"project":        proj,
				"title":          title,
				"premise":        premise,
				"chapters_total": total,
				"outline":        outline,
			}, "", "  ")
			if err := os.WriteFile(filepath.Join(dir, "outline.json"), meta, 0o644); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "project": proj, "chapters_total": total}, nil
		},
		"novel_write_chapter": func(_ context.Context, userID int64, args map[string]any) (any, error) {
			proj := sanitizeProjectSlug(fmt.Sprintf("%v", args["project"]))
			num := intFromAny(args["chapter_number"])
			chTitle, _ := args["chapter_title"].(string)
			content, _ := args["content"].(string)
			if num < 1 || num > 100 {
				return nil, errors.New("chapter_number must be between 1 and 100")
			}
			if strings.TrimSpace(content) == "" {
				return nil, errors.New("chapter content cannot be empty")
			}
			dir, err := skills.SafeWorkspacePath(dataDir, userID, filepath.Join("novels", proj))
			if err != nil {
				return nil, err
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			chFile := filepath.Join(dir, fmt.Sprintf("chapter_%03d.md", num))
			header := fmt.Sprintf("## Chapter %d: %s\n\n", num, strings.TrimSpace(chTitle))
			if err := os.WriteFile(chFile, []byte(header+strings.TrimSpace(content)+"\n"), 0o644); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true, "project": proj, "chapter_number": num, "words": len(strings.Fields(content))}, nil
		},
		"novel_compile_markdown": func(ctx context.Context, userID int64, args map[string]any) (any, error) {
			proj := sanitizeProjectSlug(fmt.Sprintf("%v", args["project"]))
			title, _ := args["title"].(string)
			total := intFromAny(args["chapters_total"])
			if total < 1 {
				return nil, errors.New("chapters_total must be >= 1")
			}
			dir, err := skills.SafeWorkspacePath(dataDir, userID, filepath.Join("novels", proj))
			if err != nil {
				return nil, err
			}
			if title == "" {
				if raw, err := os.ReadFile(filepath.Join(dir, "outline.json")); err == nil {
					var meta map[string]any
					if json.Unmarshal(raw, &meta) == nil {
						if t, ok := meta["title"].(string); ok && t != "" {
							title = t
						}
					}
				}
			}
			if title == "" {
				title = proj
			}

			var chapters []string
			var toc []string
			for i := 1; i <= total; i++ {
				chFile := filepath.Join(dir, fmt.Sprintf("chapter_%03d.md", i))
				b, err := os.ReadFile(chFile)
				if err != nil {
					return nil, fmt.Errorf("missing chapter %d (%s): cannot compile incomplete novel", i, filepath.Base(chFile))
				}
				body := string(b)
				firstLine := strings.TrimPrefix(strings.Split(body, "\n")[0], "## ")
				toc = append(toc, fmt.Sprintf("%d. %s", i, strings.TrimSpace(firstLine)))
				chapters = append(chapters, body)
			}

			var compiled strings.Builder
			compiled.WriteString("# " + title + "\n\n")
			compiled.WriteString("## Table of Contents\n\n")
			compiled.WriteString(strings.Join(toc, "\n") + "\n\n---\n\n")
			compiled.WriteString(strings.Join(chapters, "\n---\n\n"))

			outPath := filepath.Join(dir, proj+".md")
			if err := os.WriteFile(outPath, []byte(compiled.String()), 0o644); err != nil {
				return nil, err
			}
			art, err := artStore.RegisterLocal(ctx, userID, proj+".md", "text/markdown", outPath, "mineclaw")
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"ok":             true,
				"project":        proj,
				"title":          title,
				"chapters":       total,
				"artifact_id":    art.ID,
				"filename":       art.Filename,
				"download_url":   art.DownloadURL,
				"size_bytes":     art.SizeBytes,
			}, nil
		},
	}
	return mgr.RegisterBuiltin(manifest, execs)
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}
