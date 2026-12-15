package reports

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"mineclaw/internal/config"
	"mineclaw/internal/llm"
	"mineclaw/internal/store"
)

var (
	ErrNotFound  = errors.New("report not found")
	ErrForbidden = errors.New("forbidden: report belongs to another user")
)

// Report represents a generated and persisted report.
type Report struct {
	ID             string         `json:"id"`
	UserID         int64          `json:"user_id"`
	JobID          string         `json:"job_id,omitempty"`
	SessionID      string         `json:"session_id,omitempty"`
	Title          string         `json:"title"`
	ReportType     string         `json:"report_type"`
	MarkdownBody   string         `json:"markdown_body"`
	HTMLBody       string         `json:"html_body"`
	StructuredData map[string]any `json:"structured_data,omitempty"`
	ArtifactID     string         `json:"artifact_id,omitempty"`
	CreatedAt      string         `json:"created_at"`
}

// Store persists reports in SQLite.
type Store struct {
	db *store.DB
}

// NewStore creates a Report store.
func NewStore(db *store.DB) *Store {
	return &Store{db: db}
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "rep_" + hex.EncodeToString(b)
}

// Create generates safe HTML from markdownBody and persists the report.
func (s *Store) Create(ctx context.Context, r Report) (*Report, error) {
	r.Title = strings.TrimSpace(r.Title)
	if r.Title == "" {
		return nil, errors.New("report title is required")
	}
	if r.ReportType == "" {
		r.ReportType = "general"
	}
	if r.ID == "" {
		r.ID = newID()
	}
	if r.HTMLBody == "" {
		r.HTMLBody = RenderMarkdownToSafeHTML(r.Title, r.MarkdownBody)
	}
	if r.StructuredData == nil {
		r.StructuredData = map[string]any{}
	}
	structJSON, _ := json.Marshal(r.StructuredData)
	r.CreatedAt = store.NowRFC3339()

	_, err := s.db.Exec(ctx,
		`INSERT INTO reports(id, user_id, job_id, session_id, title, report_type, markdown_body, html_body, structured_json, artifact_id, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.UserID, r.JobID, r.SessionID, r.Title, r.ReportType, r.MarkdownBody, r.HTMLBody, string(structJSON), r.ArtifactID, r.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Get fetches a report by ID, enforcing ownership (unless isAdmin=true).
func (s *Store) Get(ctx context.Context, userID int64, isAdmin bool, reportID string) (*Report, error) {
	var r Report
	var sJSON string
	err := s.db.SQL().QueryRowContext(ctx,
		`SELECT id, user_id, job_id, session_id, title, report_type, markdown_body, html_body, structured_json, artifact_id, created_at
		 FROM reports WHERE id = ?`, reportID).
		Scan(&r.ID, &r.UserID, &r.JobID, &r.SessionID, &r.Title, &r.ReportType, &r.MarkdownBody, &r.HTMLBody, &sJSON, &r.ArtifactID, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !isAdmin && r.UserID != userID {
		return nil, ErrForbidden
	}
	_ = json.Unmarshal([]byte(sJSON), &r.StructuredData)
	return &r, nil
}

// GetLatestByJob returns the most recent report for jobID (used for state/signal diffing).
func (s *Store) GetLatestByJob(ctx context.Context, jobID string) (*Report, error) {
	var r Report
	var sJSON string
	err := s.db.SQL().QueryRowContext(ctx,
		`SELECT id, user_id, job_id, session_id, title, report_type, markdown_body, html_body, structured_json, artifact_id, created_at
		 FROM reports WHERE job_id = ? ORDER BY created_at DESC LIMIT 1`, jobID).
		Scan(&r.ID, &r.UserID, &r.JobID, &r.SessionID, &r.Title, &r.ReportType, &r.MarkdownBody, &r.HTMLBody, &sJSON, &r.ArtifactID, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(sJSON), &r.StructuredData)
	return &r, nil
}

// List returns reports belonging to userID.
func (s *Store) List(ctx context.Context, userID int64, reportType string, limit int) ([]Report, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var rows *sql.Rows
	var err error
	if strings.TrimSpace(reportType) != "" {
		rows, err = s.db.SQL().QueryContext(ctx,
			`SELECT id, user_id, job_id, session_id, title, report_type, markdown_body, html_body, structured_json, artifact_id, created_at
			 FROM reports WHERE user_id = ? AND report_type = ? ORDER BY created_at DESC LIMIT ?`, userID, reportType, limit)
	} else {
		rows, err = s.db.SQL().QueryContext(ctx,
			`SELECT id, user_id, job_id, session_id, title, report_type, markdown_body, html_body, structured_json, artifact_id, created_at
			 FROM reports WHERE user_id = ? ORDER BY created_at DESC LIMIT ?`, userID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Report, 0)
	for rows.Next() {
		var r Report
		var sJSON string
		if err := rows.Scan(&r.ID, &r.UserID, &r.JobID, &r.SessionID, &r.Title, &r.ReportType, &r.MarkdownBody, &r.HTMLBody, &sJSON, &r.ArtifactID, &r.CreatedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(sJSON), &r.StructuredData)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Tools exposes report_create to the agent.
func (s *Store) Tools() []config.ToolSpec {
	return []config.ToolSpec{
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "report_create",
					Description: "Generate and save a formatted Markdown+HTML report viewable in the Reports tab and embeddable in emails.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"title":           map[string]any{"type": "string"},
							"report_type":     map[string]any{"type": "string", "description": "e.g. news, stock, lottery, novel, general"},
							"markdown_body":   map[string]any{"type": "string"},
							"structured_data": map[string]any{"type": "object"},
							"artifact_id":     map[string]any{"type": "string"},
						},
						"required": []string{"title", "markdown_body"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, _ bool, args map[string]any) (any, error) {
				title, _ := args["title"].(string)
				rtype, _ := args["report_type"].(string)
				md, _ := args["markdown_body"].(string)
				artID, _ := args["artifact_id"].(string)
				sdata, _ := args["structured_data"].(map[string]any)
				rep, err := s.Create(ctx, Report{
					UserID:         userID,
					Title:          title,
					ReportType:     rtype,
					MarkdownBody:   md,
					StructuredData: sdata,
					ArtifactID:     artID,
				})
				if err != nil {
					return nil, fmt.Errorf("report_create: %w", err)
				}
				return map[string]any{"ok": true, "report_id": rep.ID, "title": rep.Title}, nil
			},
		},
	}
}
