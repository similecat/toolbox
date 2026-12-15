package scheduler

import (
	"context"
	"fmt"

	"mineclaw/internal/config"
	"mineclaw/internal/llm"
)

// Tools exposes schedule_create, schedule_list, schedule_pause, schedule_resume, schedule_delete, job_status.
func (s *Scheduler) Tools(cfgMgr *config.Manager) []config.ToolSpec {
	return []config.ToolSpec{
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "schedule_create",
					Description: "Create a scheduled job (kind='repeat' with cron/interval, kind='once' with RFC3339 run_at, or kind='long_running' for background multi-step tasks like writing a novel).",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"name":            map[string]any{"type": "string"},
							"kind":            map[string]any{"type": "string", "enum": []string{"long_running", "once", "repeat"}},
							"schedule_expr":   map[string]any{"type": "string", "description": "Cron expression (e.g. '0 8 * * *'), interval ('every 1h'), or RFC3339 timestamp for once jobs"},
							"run_at":          map[string]any{"type": "string", "description": "Optional RFC3339 timestamp for kind='once'"},
							"timezone":        map[string]any{"type": "string", "description": "IANA timezone (defaults to user.timezone)"},
							"prompt":          map[string]any{"type": "string", "description": "Prompt or instructions to execute when the job runs"},
							"payload":         map[string]any{"type": "object", "description": "Optional structured job payload"},
							"notify_policy":   map[string]any{"type": "string", "enum": []string{"always", "on_change", "on_error", "silent"}},
							"notify_channels": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"web", "email"}}},
							"max_retries":     map[string]any{"type": "integer"},
						},
						"required": []string{"name", "kind"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, _ bool, args map[string]any) (any, error) {
				name, _ := args["name"].(string)
				kind, _ := args["kind"].(string)
				expr, _ := args["schedule_expr"].(string)
				runAt, _ := args["run_at"].(string)
				tz, _ := args["timezone"].(string)
				if tz == "" && cfgMgr != nil {
					tz, _ = cfgMgr.GetInternal(ctx, userID, "user.timezone")
				}
				email := ""
				if cfgMgr != nil {
					email, _ = cfgMgr.GetInternal(ctx, userID, "user.email")
				}
				policy, _ := args["notify_policy"].(string)
				payload, _ := args["payload"].(map[string]any)
				if payload == nil {
					payload = map[string]any{}
				}
				if p, ok := args["prompt"].(string); ok && p != "" {
					payload["prompt"] = p
				}
				var chans []string
				if rawC, ok := args["notify_channels"].([]any); ok {
					for _, c := range rawC {
						if cs, ok := c.(string); ok {
							chans = append(chans, cs)
						}
					}
				}
				maxRetries := 3
				if f, ok := args["max_retries"].(float64); ok && f > 0 {
					maxRetries = int(f)
				}
				job, err := s.Create(ctx, Job{
					UserID:         userID,
					UserEmail:      email,
					Name:           name,
					Kind:           kind,
					ScheduleExpr:   expr,
					NextRunAt:      runAt,
					Timezone:       tz,
					Payload:        payload,
					NotifyPolicy:   policy,
					NotifyChannels: chans,
					MaxRetries:     maxRetries,
				})
				if err != nil {
					return nil, err
				}
				return map[string]any{"ok": true, "job": job}, nil
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "schedule_list",
					Description: "List all scheduled and long-running jobs for the current user.",
					Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
				},
			},
			Execute: func(ctx context.Context, userID int64, _ bool, _ map[string]any) (any, error) {
				jobs, err := s.List(ctx, userID, 50)
				if err != nil {
					return nil, err
				}
				return map[string]any{"jobs": jobs}, nil
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "schedule_pause",
					Description: "Pause an active scheduled job.",
					Parameters: map[string]any{
						"type":       "object",
						"properties": map[string]any{"job_id": map[string]any{"type": "string"}},
						"required":   []string{"job_id"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, isAdmin bool, args map[string]any) (any, error) {
				id, _ := args["job_id"].(string)
				if err := s.Pause(ctx, userID, isAdmin, id); err != nil {
					return nil, err
				}
				return map[string]any{"ok": true, "job_id": id, "status": "paused"}, nil
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "schedule_resume",
					Description: "Resume a paused scheduled job.",
					Parameters: map[string]any{
						"type":       "object",
						"properties": map[string]any{"job_id": map[string]any{"type": "string"}},
						"required":   []string{"job_id"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, isAdmin bool, args map[string]any) (any, error) {
				id, _ := args["job_id"].(string)
				if err := s.Resume(ctx, userID, isAdmin, id); err != nil {
					return nil, err
				}
				return map[string]any{"ok": true, "job_id": id, "status": "active"}, nil
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "schedule_delete",
					Description: "Cancel and delete a scheduled job.",
					Parameters: map[string]any{
						"type":       "object",
						"properties": map[string]any{"job_id": map[string]any{"type": "string"}},
						"required":   []string{"job_id"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, isAdmin bool, args map[string]any) (any, error) {
				id, _ := args["job_id"].(string)
				if err := s.Delete(ctx, userID, isAdmin, id); err != nil {
					return nil, err
				}
				return map[string]any{"deleted": true, "job_id": id}, nil
			},
		},
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "job_status",
					Description: "Check status, progress, and recent runs of a scheduled or long-running job.",
					Parameters: map[string]any{
						"type":       "object",
						"properties": map[string]any{"job_id": map[string]any{"type": "string"}},
						"required":   []string{"job_id"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, isAdmin bool, args map[string]any) (any, error) {
				id, _ := args["job_id"].(string)
				j, err := s.Get(ctx, userID, isAdmin, id)
				if err != nil {
					return nil, fmt.Errorf("job_status: %w", err)
				}
				runs, _ := s.ListRuns(ctx, id, 10)
				return map[string]any{"job": j, "runs": runs}, nil
			},
		},
	}
}
