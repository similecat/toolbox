package builtins

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"mineclaw/internal/artifacts"
	"mineclaw/internal/config"
	"mineclaw/internal/llm"
	"mineclaw/internal/skills"
)

const maxImageBytes = 20 * 1024 * 1024 // 20 MiB

// RegisterVision registers the image_analyze built-in tool for multimodal vision inspection.
func RegisterVision(mgr *skills.Manager, artStore *artifacts.Store, llmClient llm.Client, cfgMgr *config.Manager) error {
	manifest := skills.Manifest{
		Name:        "vision",
		Version:     "1.0.0",
		Description: "Analyze uploaded images (e.g. lottery tickets, receipts, charts) using a vision-capable LLM peer.",
		Runtime:     "builtin",
		Permissions: skills.Permissions{Network: true, Filesystem: "workspace_only", TimeoutSec: 120},
		Tools: []skills.ToolManifest{
			{
				Name:        "image_analyze",
				Description: "Inspect an uploaded image artifact and answer a prompt or extract structured information (such as lottery ticket numbers and draw date).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"artifact_id": map[string]any{"type": "string", "description": "ID of the uploaded image artifact"},
						"prompt":      map[string]any{"type": "string", "description": "Instructions for what to extract or analyze in the image"},
					},
					"required": []string{"artifact_id", "prompt"},
				},
			},
		},
	}

	execs := map[string]skills.BuiltinExecutor{
		"image_analyze": func(ctx context.Context, userID int64, args map[string]any) (any, error) {
			if llmClient == nil {
				return nil, errors.New("vision: LLM client not configured")
			}
			artID, _ := args["artifact_id"].(string)
			prompt, _ := args["prompt"].(string)
			if strings.TrimSpace(artID) == "" || strings.TrimSpace(prompt) == "" {
				return nil, errors.New("artifact_id and prompt are required")
			}

			art, err := artStore.Get(ctx, userID, artID)
			if err != nil {
				return nil, err
			}
			info, err := os.Stat(art.LocalPath)
			if err != nil {
				return nil, err
			}
			if info.Size() > maxImageBytes {
				return nil, fmt.Errorf("image exceeds maximum size of 20 MiB (%d bytes)", info.Size())
			}
			raw, err := os.ReadFile(art.LocalPath)
			if err != nil {
				return nil, err
			}
			detectedMime := http.DetectContentType(raw)
			if !strings.HasPrefix(detectedMime, "image/") {
				return nil, fmt.Errorf("artifact %q is not a valid image (detected MIME: %s)", artID, detectedMime)
			}

			model := ""
			if cfgMgr != nil {
				model, _ = cfgMgr.GetInternal(ctx, userID, "llm.vision_model")
				if model == "" {
					model, _ = cfgMgr.GetInternal(ctx, userID, "llm.default_model")
				}
			}
			if model == "" {
				if models, err := llmClient.ListModels(ctx); err == nil {
					for _, m := range models {
						if m.Vision {
							model = m.Name
							break
						}
					}
					if model == "" && len(models) > 0 {
						model = models[0].Name
					}
				}
			}

			dataURI := fmt.Sprintf("data:%s;base64,%s", detectedMime, base64.StdEncoding.EncodeToString(raw))
			resp, err := llmClient.ChatCompletion(ctx, llm.ChatRequest{
				Model: model,
				Messages: []llm.Message{
					{
						Role: "user",
						Content: []llm.ContentPart{
							{Type: "text", Text: prompt},
							{Type: "image_url", ImageURL: &llm.ImageURL{URL: dataURI, Detail: "high"}},
						},
					},
				},
			})
			if err != nil {
				return nil, fmt.Errorf("vision analysis failed: %w", err)
			}
			return map[string]any{
				"artifact_id": artID,
				"mime_type":   detectedMime,
				"model":       resp.Model,
				"analysis":    resp.Choices[0].Message.TextContent(),
			}, nil
		},
	}
	return mgr.RegisterBuiltin(manifest, execs)
}
