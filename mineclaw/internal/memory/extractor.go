package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"mineclaw/internal/llm"
	"mineclaw/internal/store"
)

const (
	DefaultSummaryThreshold = 40
	DefaultKeepRecent       = 16
)

// SessionSummary stores a rolling summary of older conversation turns.
type SessionSummary struct {
	SessionID   string `json:"session_id"`
	UserID      int64  `json:"user_id"`
	SummaryText string `json:"summary_text"`
	LastMsgID   int64  `json:"last_msg_id"`
	UpdatedAt   string `json:"updated_at"`
}

// GetSessionSummary fetches the current rolling summary for sessionID.
func (s *Store) GetSessionSummary(ctx context.Context, sessionID string) (*SessionSummary, error) {
	var sum SessionSummary
	err := s.db.SQL().QueryRowContext(ctx,
		`SELECT session_id, user_id, summary_text, last_msg_id, updated_at FROM session_summaries WHERE session_id = ?`,
		sessionID).Scan(&sum.SessionID, &sum.UserID, &sum.SummaryText, &sum.LastMsgID, &sum.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sum, nil
}

// SaveSessionSummary upserts a rolling session summary.
func (s *Store) SaveSessionSummary(ctx context.Context, sum SessionSummary) error {
	now := store.NowRFC3339()
	_, err := s.db.Exec(ctx,
		`INSERT INTO session_summaries(session_id, user_id, summary_text, last_msg_id, updated_at) VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET summary_text=excluded.summary_text, last_msg_id=excluded.last_msg_id, updated_at=excluded.updated_at`,
		sum.SessionID, sum.UserID, sum.SummaryText, sum.LastMsgID, now)
	return err
}

// MaybeCompressSession checks if a session has more than threshold unsummarized messages,
// compresses older turns into session_summaries while keeping keepRecent turns verbatim.
func (s *Store) MaybeCompressSession(ctx context.Context, llmClient llm.Client, model string, userID int64, sessionID string, threshold, keepRecent int) (*SessionSummary, error) {
	if threshold <= 0 {
		threshold = DefaultSummaryThreshold
	}
	if keepRecent <= 0 || keepRecent >= threshold {
		keepRecent = DefaultKeepRecent
	}

	existing, err := s.GetSessionSummary(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	lastID := int64(0)
	prevSummary := ""
	if existing != nil {
		lastID = existing.LastMsgID
		prevSummary = existing.SummaryText
	}

	rows, err := s.db.SQL().QueryContext(ctx,
		`SELECT id, role, content FROM messages WHERE session_id = ? AND user_id = ? AND id > ? ORDER BY id ASC`,
		sessionID, userID, lastID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type msgRow struct {
		id      int64
		role    string
		content string
	}
	var msgs []msgRow
	for rows.Next() {
		var r msgRow
		if err := rows.Scan(&r.id, &r.role, &r.content); err != nil {
			return nil, err
		}
		msgs = append(msgs, r)
	}
	if len(msgs) <= threshold {
		return existing, nil
	}

	toCompress := msgs[:len(msgs)-keepRecent]
	var transcript strings.Builder
	if prevSummary != "" {
		transcript.WriteString("Previous summary:\n")
		transcript.WriteString(prevSummary)
		transcript.WriteString("\n\nNewer messages:\n")
	}
	for _, m := range toCompress {
		c := m.content
		if len(c) > 600 {
			c = c[:600] + "..."
		}
		transcript.WriteString(fmt.Sprintf("%s: %s\n", m.role, c))
	}

	summaryText := ""
	if llmClient != nil {
		resp, err := llmClient.ChatCompletion(ctx, llm.ChatRequest{
			Model: model,
			Messages: []llm.Message{
				{Role: "system", Content: "Summarize the conversation concisely, preserving key facts, decisions, user preferences, and pending tasks in under 250 words."},
				{Role: "user", Content: transcript.String()},
			},
			MaxTokens: 400,
		})
		if err == nil && len(resp.Choices) > 0 {
			summaryText = strings.TrimSpace(resp.Choices[0].Message.TextContent())
		}
	}
	if summaryText == "" {
		// Deterministic extractive fallback when LLM is unavailable or mocked as nil.
		lines := strings.Split(strings.TrimSpace(transcript.String()), "\n")
		if len(lines) > 12 {
			lines = lines[len(lines)-12:]
		}
		summaryText = strings.Join(lines, "\n")
	}

	newSum := SessionSummary{
		SessionID:   sessionID,
		UserID:      userID,
		SummaryText: summaryText,
		LastMsgID:   toCompress[len(toCompress)-1].id,
		UpdatedAt:   store.NowRFC3339(),
	}
	if err := s.SaveSessionSummary(ctx, newSum); err != nil {
		return nil, err
	}
	return &newSum, nil
}
