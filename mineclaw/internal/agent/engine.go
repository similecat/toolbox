package agent

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"mineclaw/internal/artifacts"
	"mineclaw/internal/config"
	"mineclaw/internal/llm"
	"mineclaw/internal/memory"
	"mineclaw/internal/notify"
	"mineclaw/internal/reports"
	"mineclaw/internal/scheduler"
	"mineclaw/internal/skills"
	"mineclaw/internal/store"
)

// Session represents a user chat session.
type Session struct {
	ID         string `json:"id"`
	UserID     int64  `json:"user_id"`
	Title      string `json:"title"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	LastActive string `json:"last_active_at"`
}

// StoredMessage represents a persisted chat turn.
type StoredMessage struct {
	ID          int64    `json:"id"`
	SessionID   string   `json:"session_id"`
	UserID      int64    `json:"user_id"`
	Role        string   `json:"role"`
	Content     string   `json:"content"`
	ToolCalls   string   `json:"tool_calls_json,omitempty"`
	ToolCallID  string   `json:"tool_call_id,omitempty"`
	Artifacts   []string `json:"artifacts,omitempty"`
	CreatedAt   string   `json:"created_at"`
}

// ChatRequest is the input to Engine.HandleMessage.
type ChatRequest struct {
	UserID      int64    `json:"user_id"`
	UserEmail   string   `json:"user_email,omitempty"`
	IsAdmin     bool     `json:"is_admin"`
	SessionID   string   `json:"session_id,omitempty"`
	Message     string   `json:"message"`
	Attachments []string `json:"attachments,omitempty"` // artifact IDs
	Model       string   `json:"model,omitempty"`
}

// ToolTraceEntry records a single tool call executed during a chat turn.
type ToolTraceEntry struct {
	Name   string `json:"name"`
	Args   string `json:"args"`
	Result string `json:"result"`
	Error  string `json:"error,omitempty"`
}

// ChatResponse is the output of Engine.HandleMessage.
type ChatResponse struct {
	SessionID string           `json:"session_id"`
	Reply     string           `json:"reply"`
	Model     string           `json:"model,omitempty"`
	ToolTrace []ToolTraceEntry `json:"tool_trace,omitempty"`
	Artifacts []string         `json:"artifacts,omitempty"`
}

// Engine is the Mineclaw Agent Orchestrator (ReAct loop + sessions + job runner).
type Engine struct {
	db        *store.DB
	llmClient llm.Client
	cfgMgr    *config.Manager
	memStore  *memory.Store
	artStore  *artifacts.Store
	skillMgr  *skills.Manager
	reportSt  *reports.Store
	notifier  *notify.Router
	sched     *scheduler.Scheduler
	registry  *Registry
	logger    *slog.Logger
	maxSteps  int
}

// Dependencies bundles all subsystems required by Engine.
type Dependencies struct {
	DB        *store.DB
	LLM       llm.Client
	Config    *config.Manager
	Memory    *memory.Store
	Artifacts *artifacts.Store
	Skills    *skills.Manager
	Reports   *reports.Store
	Notifier  *notify.Router
	Scheduler *scheduler.Scheduler
	Registry  *Registry
	Logger    *slog.Logger
}

// NewEngine constructs an Agent Engine and wires it as the Scheduler's JobRunner.
func NewEngine(d Dependencies) *Engine {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	e := &Engine{
		db:        d.DB,
		llmClient: d.LLM,
		cfgMgr:    d.Config,
		memStore:  d.Memory,
		artStore:  d.Artifacts,
		skillMgr:  d.Skills,
		reportSt:  d.Reports,
		notifier:  d.Notifier,
		sched:     d.Scheduler,
		registry:  d.Registry,
		logger:    d.Logger,
		maxSteps:  10,
	}
	if d.Scheduler != nil {
		d.Scheduler.SetRunner(e.ExecuteScheduledJob)
	}
	return e
}

func newSessionID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "sess_" + hex.EncodeToString(b)
}

// CreateSession creates a new chat session for userID.
func (e *Engine) CreateSession(ctx context.Context, userID int64, title string) (*Session, error) {
	if strings.TrimSpace(title) == "" {
		title = "New Chat"
	}
	now := store.NowRFC3339()
	s := &Session{
		ID:         newSessionID(),
		UserID:     userID,
		Title:      title,
		CreatedAt:  now,
		UpdatedAt:  now,
		LastActive: now,
	}
	_, err := e.db.Exec(ctx,
		`INSERT INTO sessions(id, user_id, title, created_at, updated_at) VALUES(?, ?, ?, ?, ?)`,
		s.ID, s.UserID, s.Title, s.CreatedAt, s.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// GetSession retrieves a session verifying user ownership.
func (e *Engine) GetSession(ctx context.Context, userID int64, isAdmin bool, sessionID string) (*Session, error) {
	row := e.db.SQL().QueryRowContext(ctx,
		`SELECT id, user_id, title, created_at, updated_at FROM sessions WHERE id = ?`, sessionID)
	var s Session
	if err := row.Scan(&s.ID, &s.UserID, &s.Title, &s.CreatedAt, &s.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errors.New("session not found")
		}
		return nil, err
	}
	s.LastActive = s.UpdatedAt
	if !isAdmin && s.UserID != userID {
		return nil, errors.New("forbidden: session belongs to another user")
	}
	return &s, nil
}

// ListSessions returns recent sessions for userID.
func (e *Engine) ListSessions(ctx context.Context, userID int64, limit int) ([]Session, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := e.db.SQL().QueryContext(ctx,
		`SELECT id, user_id, title, created_at, updated_at FROM sessions WHERE user_id = ? ORDER BY updated_at DESC LIMIT ?`,
		userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Session, 0)
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.ID, &s.UserID, &s.Title, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, err
		}
		s.LastActive = s.UpdatedAt
		out = append(out, s)
	}
	return out, rows.Err()
}

// DeleteSession deletes a session owned by userID.
func (e *Engine) DeleteSession(ctx context.Context, userID int64, isAdmin bool, sessionID string) error {
	if _, err := e.GetSession(ctx, userID, isAdmin, sessionID); err != nil {
		return err
	}
	_, err := e.db.Exec(ctx, `DELETE FROM sessions WHERE id = ?`, sessionID)
	return err
}

// ListMessages returns messages for sessionID in chronological order.
func (e *Engine) ListMessages(ctx context.Context, sessionID string, limit int) ([]StoredMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := e.db.SQL().QueryContext(ctx,
		`SELECT id, session_id, user_id, role, content, tool_calls_json, attachments_json, created_at
		 FROM (SELECT * FROM messages WHERE session_id = ? ORDER BY id DESC LIMIT ?) ORDER BY id ASC`,
		sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]StoredMessage, 0)
	for rows.Next() {
		var m StoredMessage
		var attJSON string
		if err := rows.Scan(&m.ID, &m.SessionID, &m.UserID, &m.Role, &m.Content, &m.ToolCalls, &attJSON, &m.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(attJSON), &m.Artifacts)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (e *Engine) appendMessage(ctx context.Context, m StoredMessage) error {
	attJSON, _ := json.Marshal(m.Artifacts)
	if len(attJSON) == 0 || string(attJSON) == "null" {
		attJSON = []byte("[]")
	}
	tcJSON := m.ToolCalls
	if tcJSON == "" {
		tcJSON = "[]"
	}
	now := store.NowRFC3339()
	_, err := e.db.Exec(ctx,
		`INSERT INTO messages(session_id, user_id, role, content, tool_calls_json, attachments_json, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?)`,
		m.SessionID, m.UserID, m.Role, m.Content, tcJSON, string(attJSON), now)
	if err == nil {
		_, _ = e.db.Exec(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, now, m.SessionID)
	}
	return err
}

// HandleMessage runs the ReAct loop for a user message and returns the assistant response.
func (e *Engine) HandleMessage(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	if strings.TrimSpace(req.Message) == "" && len(req.Attachments) == 0 {
		return nil, errors.New("message or attachments required")
	}

	var sess *Session
	var err error
	if req.SessionID != "" {
		sess, err = e.GetSession(ctx, req.UserID, req.IsAdmin, req.SessionID)
		if err != nil {
			return nil, err
		}
	} else {
		title := strings.TrimSpace(req.Message)
		if len(title) > 48 {
			title = title[:48] + "..."
		}
		sess, err = e.CreateSession(ctx, req.UserID, title)
		if err != nil {
			return nil, err
		}
	}

	userContent := req.Message
	if len(req.Attachments) > 0 {
		userContent += fmt.Sprintf("\n\n[Attached artifact_ids: %s]", strings.Join(req.Attachments, ", "))
	}
	_ = e.appendMessage(ctx, StoredMessage{
		SessionID: sess.ID,
		UserID:    req.UserID,
		Role:      "user",
		Content:   userContent,
		Artifacts: req.Attachments,
	})

	sysPrompt := e.buildSystemPrompt(ctx, req.UserID, sess.ID, req.Message)
	history, _ := e.ListMessages(ctx, sess.ID, 30)

	llmMsgs := make([]llm.Message, 0, len(history)+2)
	llmMsgs = append(llmMsgs, llm.Message{Role: "system", Content: sysPrompt})
	for _, h := range history {
		m := llm.Message{
			Role:       h.Role,
			Content:    h.Content,
			ToolCallID: h.ToolCallID,
		}
		if h.ToolCalls != "" {
			var tcs []llm.ToolCall
			if json.Unmarshal([]byte(h.ToolCalls), &tcs) == nil {
				m.ToolCalls = tcs
			}
		}
		llmMsgs = append(llmMsgs, m)
	}

	model := req.Model
	if model == "" && e.cfgMgr != nil {
		model, _ = e.cfgMgr.GetInternal(ctx, req.UserID, "llm.default_model")
	}
	tools := e.registry.LLMTools(ctx)

	var trace []ToolTraceEntry
	var finalReply string
	var usedModel string

	for step := 0; step < e.maxSteps; step++ {
		resp, err := e.llmClient.ChatCompletion(ctx, llm.ChatRequest{
			Model:    model,
			Messages: llmMsgs,
			Tools:    tools,
		})
		if err != nil {
			return nil, fmt.Errorf("llm call failed: %w", err)
		}
		usedModel = resp.Model
		if len(resp.Choices) == 0 {
			return nil, errors.New("llm returned empty choices")
		}
		msg := resp.Choices[0].Message

		if len(msg.ToolCalls) == 0 {
			finalReply = msg.TextContent()
			_ = e.appendMessage(ctx, StoredMessage{
				SessionID: sess.ID,
				UserID:    req.UserID,
				Role:      "assistant",
				Content:   finalReply,
			})
			break
		}

		tcJSON, _ := json.Marshal(msg.ToolCalls)
		_ = e.appendMessage(ctx, StoredMessage{
			SessionID: sess.ID,
			UserID:    req.UserID,
			Role:      "assistant",
			Content:   msg.TextContent(),
			ToolCalls: string(tcJSON),
		})
		llmMsgs = append(llmMsgs, llm.Message{
			Role:      "assistant",
			Content:   msg.TextContent(),
			ToolCalls: msg.ToolCalls,
		})

		for _, tc := range msg.ToolCalls {
			resStr, execErr := e.registry.Execute(ctx, req.UserID, req.IsAdmin, tc.Function.Name, tc.Function.Arguments)
			entry := ToolTraceEntry{
				Name:   tc.Function.Name,
				Args:   tc.Function.Arguments,
				Result: resStr,
			}
			if execErr != nil {
				entry.Error = execErr.Error()
			}
			trace = append(trace, entry)

			_ = e.appendMessage(ctx, StoredMessage{
				SessionID:  sess.ID,
				UserID:     req.UserID,
				Role:       "tool",
				Content:    resStr,
				ToolCallID: tc.ID,
			})
			llmMsgs = append(llmMsgs, llm.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    resStr,
			})
		}

		if step == e.maxSteps-1 {
			finalReply = "I reached the maximum tool-call steps for this turn. Please let me know if you'd like me to continue."
			_ = e.appendMessage(ctx, StoredMessage{
				SessionID: sess.ID,
				UserID:    req.UserID,
				Role:      "assistant",
				Content:   finalReply,
			})
		}
	}

	return &ChatResponse{
		SessionID: sess.ID,
		Reply:     finalReply,
		Model:     usedModel,
		ToolTrace: trace,
	}, nil
}

func (e *Engine) buildSystemPrompt(ctx context.Context, userID int64, sessionID, userMsg string) string {
	var b strings.Builder
	tz := "UTC"
	if e.cfgMgr != nil {
		if v, _ := e.cfgMgr.GetInternal(ctx, userID, "user.timezone"); v != "" {
			tz = v
		}
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	b.WriteString("You are Mineclaw, an autonomous personal AI assistant integrated into Toolbox.\n")
	b.WriteString("You can use tools to search the web, analyze images, manipulate PDFs, analyze stocks, write long-form novels, manage memories, configure settings, schedule jobs, generate reports, and send notifications.\n")
	b.WriteString(fmt.Sprintf("Current time (%s): %s\n", tz, time.Now().In(loc).Format(time.RFC3339)))

	if e.memStore != nil {
		if sum, err := e.memStore.GetSessionSummary(ctx, sessionID); err == nil && sum != nil && sum.SummaryText != "" {
			b.WriteString("\n## Conversation Summary\n")
			b.WriteString(sum.SummaryText + "\n")
		}
		if mems, err := e.memStore.Search(ctx, userID, userMsg, 8); err == nil && len(mems) > 0 {
			b.WriteString("\n## Recalled User Memories\n")
			for _, m := range mems {
				b.WriteString(fmt.Sprintf("- [%s] %s: %s\n", m.Category, m.Key, m.Content))
			}
		}
	}

	if e.skillMgr != nil {
		if instr := e.skillMgr.ActiveInstructions(); instr != "" {
			b.WriteString("\n## Installed Skills\n")
			b.WriteString(instr + "\n")
		}
	}
	return b.String()
}

// ExecuteScheduledJob bridges scheduler jobs into the Agent Engine / built-in skills.
func (e *Engine) ExecuteScheduledJob(ctx context.Context, job *scheduler.Job, saveCheckpoint scheduler.CheckpointSaver) (*scheduler.RunResult, error) {
	prompt, _ := job.Payload["prompt"].(string)
	if prompt == "" {
		prompt = fmt.Sprintf("Execute scheduled task: %s", job.Name)
	}

	resp, err := e.HandleMessage(ctx, ChatRequest{
		UserID:    job.UserID,
		UserEmail: job.UserEmail,
		SessionID: job.SessionID,
		Message:   prompt,
	})
	if err != nil {
		return nil, err
	}

	changed := false
	newState := map[string]any{}
	for k, v := range job.State {
		newState[k] = v
	}
	// Detect signal change if stock_analysis tool ran
	for _, tr := range resp.ToolTrace {
		if tr.Name == "stock_analyze" {
			var parsed map[string]any
			if json.Unmarshal([]byte(tr.Result), &parsed) == nil {
				if sig, ok := parsed["signal"].(string); ok && sig != "" {
					prev, _ := job.State["last_signal"].(string)
					if prev != "" && prev != sig {
						changed = true
					}
					newState["last_signal"] = sig
				}
			}
		}
	}

	return &scheduler.RunResult{
		Summary:      resp.Reply,
		MarkdownBody: resp.Reply,
		ReportType:   "scheduled",
		NewState:     newState,
		Changed:      changed,
		Urgent:       changed,
		ArtifactIDs:  resp.Artifacts,
	}, nil
}
