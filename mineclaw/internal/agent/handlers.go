package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"mineclaw/internal/memory"
	"mineclaw/internal/mesh"
	"mineclaw/internal/scheduler"
)

// RegisterHandlers wires all Relay/P2P RPC endpoints onto the mesh.Runtime.
func (e *Engine) RegisterHandlers(rt *mesh.Runtime) {
	rt.RegisterJSONHandler("agent.status", func(ctx context.Context, _ []byte) (int, any) {
		var stats any
		if e.llmClient != nil {
			stats = e.llmClient.Stats()
		}
		return http.StatusOK, map[string]any{
			"ok":        true,
			"worker_id": rt.WorkerID(),
			"service":   "mineclaw",
			"llm_stats": stats,
		}
	})

	rt.RegisterJSONHandler("agent.chat", func(ctx context.Context, payload []byte) (int, any) {
		var cr ChatRequest
		if err := json.Unmarshal(payload, &cr); err != nil {
			return http.StatusBadRequest, map[string]any{"error": "invalid request JSON"}
		}
		resp, err := e.HandleMessage(ctx, cr)
		if err != nil {
			return http.StatusInternalServerError, map[string]any{"error": err.Error()}
		}
		return http.StatusOK, resp
	})

	// Sessions
	rt.RegisterJSONHandler("agent.sessions", func(ctx context.Context, payload []byte) (int, any) {
		var body struct {
			UserID int64  `json:"user_id"`
			Action string `json:"action"` // list, create, get, delete
			ID     string `json:"session_id"`
			Title  string `json:"title"`
			Admin  bool   `json:"is_admin"`
		}
		_ = json.Unmarshal(payload, &body)
		switch body.Action {
		case "create":
			s, err := e.CreateSession(ctx, body.UserID, body.Title)
			if err != nil {
				return http.StatusInternalServerError, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"session": s}
		case "get":
			s, err := e.GetSession(ctx, body.UserID, body.Admin, body.ID)
			if err != nil {
				return http.StatusNotFound, map[string]any{"error": err.Error()}
			}
			msgs, _ := e.ListMessages(ctx, s.ID, 100)
			return http.StatusOK, map[string]any{"session": s, "messages": msgs}
		case "delete":
			if err := e.DeleteSession(ctx, body.UserID, body.Admin, body.ID); err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"deleted": true}
		default:
			list, err := e.ListSessions(ctx, body.UserID, 50)
			if err != nil {
				return http.StatusInternalServerError, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"sessions": list}
		}
	})

	// Jobs
	rt.RegisterJSONHandler("agent.jobs", func(ctx context.Context, payload []byte) (int, any) {
		var body struct {
			UserID         int64          `json:"user_id"`
			UserEmail      string         `json:"user_email"`
			IsAdmin        bool           `json:"is_admin"`
			Action         string         `json:"action"` // list, create, get, pause, resume, cancel, delete
			JobID          string         `json:"job_id"`
			Name           string         `json:"name"`
			Kind           string         `json:"kind"`
			ScheduleExpr   string         `json:"schedule_expr"`
			NextRunAt      string         `json:"next_run_at"`
			Timezone       string         `json:"timezone"`
			Prompt         string         `json:"prompt"`
			Payload        map[string]any `json:"payload"`
			NotifyPolicy   string         `json:"notify_policy"`
			NotifyChannels []string       `json:"notify_channels"`
			MaxRetries     int            `json:"max_retries"`
		}
		_ = json.Unmarshal(payload, &body)
		switch body.Action {
		case "create":
			p := body.Payload
			if p == nil {
				p = map[string]any{}
			}
			if body.Prompt != "" {
				p["prompt"] = body.Prompt
			}
			j, err := e.sched.Create(ctx, scheduler.Job{
				UserID: body.UserID, UserEmail: body.UserEmail, Name: body.Name, Kind: body.Kind,
				ScheduleExpr: body.ScheduleExpr, NextRunAt: body.NextRunAt, Timezone: body.Timezone,
				Payload: p, NotifyPolicy: body.NotifyPolicy, NotifyChannels: body.NotifyChannels, MaxRetries: body.MaxRetries,
			})
			if err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"job": j}
		case "get":
			j, err := e.sched.Get(ctx, body.UserID, body.IsAdmin, body.JobID)
			if err != nil {
				return http.StatusNotFound, map[string]any{"error": err.Error()}
			}
			runs, _ := e.sched.ListRuns(ctx, j.ID, 20)
			return http.StatusOK, map[string]any{"job": j, "runs": runs}
		case "pause":
			if err := e.sched.Pause(ctx, body.UserID, body.IsAdmin, body.JobID); err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true}
		case "resume":
			if err := e.sched.Resume(ctx, body.UserID, body.IsAdmin, body.JobID); err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true}
		case "cancel":
			if err := e.sched.Cancel(ctx, body.UserID, body.IsAdmin, body.JobID); err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true}
		case "delete":
			if err := e.sched.Delete(ctx, body.UserID, body.IsAdmin, body.JobID); err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"deleted": true}
		default:
			list, err := e.sched.List(ctx, body.UserID, 50)
			if err != nil {
				return http.StatusInternalServerError, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"jobs": list}
		}
	})

	// Reports
	rt.RegisterJSONHandler("agent.reports", func(ctx context.Context, payload []byte) (int, any) {
		var body struct {
			UserID   int64  `json:"user_id"`
			IsAdmin  bool   `json:"is_admin"`
			Action   string `json:"action"` // list, get
			ReportID string `json:"report_id"`
			Type     string `json:"report_type"`
		}
		_ = json.Unmarshal(payload, &body)
		if body.Action == "get" {
			rep, err := e.reportSt.Get(ctx, body.UserID, body.IsAdmin, body.ReportID)
			if err != nil {
				return http.StatusNotFound, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"report": rep}
		}
		list, err := e.reportSt.List(ctx, body.UserID, body.Type, 50)
		if err != nil {
			return http.StatusInternalServerError, map[string]any{"error": err.Error()}
		}
		return http.StatusOK, map[string]any{"reports": list}
	})

	// Skills
	rt.RegisterJSONHandler("agent.skills", func(ctx context.Context, payload []byte) (int, any) {
		var body struct {
			UserID  int64  `json:"user_id"`
			Action  string `json:"action"` // list, install, update, uninstall, toggle
			Source  string `json:"source"`
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		}
		_ = json.Unmarshal(payload, &body)
		switch body.Action {
		case "install":
			s, err := e.skillMgr.Install(ctx, body.Source)
			if err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"skill": s}
		case "update":
			s, err := e.skillMgr.Update(ctx, body.Name, body.Source)
			if err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"skill": s}
		case "uninstall":
			if err := e.skillMgr.Uninstall(ctx, body.Name); err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"uninstalled": true}
		case "toggle":
			s, err := e.skillMgr.SetEnabled(ctx, body.Name, body.Enabled)
			if err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true, "skill": s}
		default:
			return http.StatusOK, map[string]any{"skills": e.skillMgr.List()}
		}
	})

	// Memory
	rt.RegisterJSONHandler("agent.memory", func(ctx context.Context, payload []byte) (int, any) {
		var body struct {
			UserID   int64    `json:"user_id"`
			IsAdmin  bool     `json:"is_admin"`
			Action   string   `json:"action"` // list, search, add, delete
			Query    string   `json:"query"`
			Category string   `json:"category"`
			Key      string   `json:"key"`
			Content  string   `json:"content"`
			Tags     []string `json:"tags"`
			ID       string   `json:"id"`
		}
		_ = json.Unmarshal(payload, &body)
		switch body.Action {
		case "search":
			list, err := e.memStore.Search(ctx, body.UserID, body.Query, 20)
			if err != nil {
				return http.StatusInternalServerError, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"memories": list}
		case "add":
			m, err := e.memStore.Upsert(ctx, memory.Memory{
				UserID:   body.UserID,
				Category: body.Category,
				Key:      body.Key,
				Content:  body.Content,
				Tags:     body.Tags,
			})
			if err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"memory": m}
		case "delete":
			if err := e.memStore.Delete(ctx, body.UserID, body.ID); err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"deleted": true}
		default:
			list, err := e.memStore.List(ctx, body.UserID, body.Category, 100)
			if err != nil {
				return http.StatusInternalServerError, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"memories": list}
		}
	})

	// Config
	rt.RegisterJSONHandler("agent.config", func(ctx context.Context, payload []byte) (int, any) {
		var body struct {
			UserID  int64  `json:"user_id"`
			IsAdmin bool   `json:"is_admin"`
			Action  string `json:"action"` // list, set, reset
			Key     string `json:"key"`
			Value   string `json:"value"`
			Global  bool   `json:"global"`
		}
		_ = json.Unmarshal(payload, &body)
		switch body.Action {
		case "set":
			if err := e.cfgMgr.Set(ctx, body.UserID, body.Key, body.Value, body.Global, body.IsAdmin); err != nil {
				code := http.StatusBadRequest
				if strings.Contains(err.Error(), "admin") {
					code = http.StatusForbidden
				}
				return code, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true}
		case "reset":
			if err := e.cfgMgr.Reset(ctx, body.UserID, body.Key, body.Global, body.IsAdmin); err != nil {
				return http.StatusBadRequest, map[string]any{"error": err.Error()}
			}
			return http.StatusOK, map[string]any{"ok": true}
		default:
			list, err := e.cfgMgr.ListMasked(ctx, body.UserID)
			if err != nil {
				return http.StatusInternalServerError, map[string]any{"error": fmt.Sprintf("%v", err)}
			}
			return http.StatusOK, map[string]any{"configs": list}
		}
	})
}
