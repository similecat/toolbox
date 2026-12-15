package memory

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"mineclaw/internal/store"
)

const MaxMemoryBytes = 16 * 1024

// Memory represents a persisted user memory item.
type Memory struct {
	ID              string   `json:"id"`
	UserID          int64    `json:"user_id"`
	Category        string   `json:"category"` // profile, fact, project, episodic
	Key             string   `json:"key"`
	Content         string   `json:"content"`
	Tags            []string `json:"tags"`
	Importance      int      `json:"importance"`
	Pinned          bool     `json:"pinned"`
	SourceSessionID string   `json:"source_session_id,omitempty"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
	LastAccessedAt  string   `json:"last_accessed_at"`
}

// Store provides multi-user isolated CRUD and FTS5 BM25 search over memories.
type Store struct {
	db *store.DB
}

// NewStore creates a Memory store backed by SQLite.
func NewStore(db *store.DB) *Store {
	return &Store{db: db}
}

func newID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

func validCategory(c string) string {
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "profile", "fact", "project", "episodic":
		return strings.ToLower(strings.TrimSpace(c))
	default:
		return "fact"
	}
}

// Upsert inserts a new memory or updates an existing one with the same (user_id, key).
func (s *Store) Upsert(ctx context.Context, m Memory) (Memory, error) {
	m.Content = strings.TrimSpace(m.Content)
	if m.Content == "" {
		return Memory{}, errors.New("memory content cannot be empty")
	}
	if len(m.Content) > MaxMemoryBytes {
		return Memory{}, fmt.Errorf("memory content exceeds maximum size of %d bytes", MaxMemoryBytes)
	}
	m.Category = validCategory(m.Category)
	m.Key = strings.TrimSpace(m.Key)
	if m.Importance < 1 || m.Importance > 10 {
		m.Importance = 5
	}
	if m.Tags == nil {
		m.Tags = []string{}
	}
	tagsBytes, _ := json.Marshal(m.Tags)
	tagsJSON := string(tagsBytes)
	now := store.NowRFC3339()

	pinInt := 0
	if m.Pinned {
		pinInt = 1
	}

	var result Memory
	err := s.db.WithWriteLock(func() error {
		// Deduplicate by (user_id, key) when key is non-empty.
		existingID := m.ID
		if existingID == "" && m.Key != "" {
			var found string
			err := s.db.SQL().QueryRowContext(ctx,
				`SELECT id FROM memories WHERE user_id = ? AND key = ? LIMIT 1`,
				m.UserID, m.Key).Scan(&found)
			if err == nil {
				existingID = found
			}
		}

		tx, err := s.db.SQL().BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if existingID != "" {
			res, err := tx.ExecContext(ctx,
				`UPDATE memories SET category=?, key=?, content=?, tags_json=?, importance=?, pinned=?, updated_at=?, last_accessed_at=?
				 WHERE id=? AND user_id=?`,
				m.Category, m.Key, m.Content, tagsJSON, m.Importance, pinInt, now, now, existingID, m.UserID)
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			aff, _ := res.RowsAffected()
			if aff > 0 {
				_, _ = tx.ExecContext(ctx, `DELETE FROM memories_fts WHERE memory_id = ?`, existingID)
				_, err = tx.ExecContext(ctx,
					`INSERT INTO memories_fts(memory_id, user_id, key, content, tags_json) VALUES(?, ?, ?, ?, ?)`,
					existingID, m.UserID, m.Key, m.Content, tagsJSON)
				if err != nil {
					_ = tx.Rollback()
					return err
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				m.ID = existingID
				m.UpdatedAt = now
				m.LastAccessedAt = now
				result = m
				return nil
			}
		}

		if m.ID == "" {
			m.ID = newID("mem")
		}
		m.CreatedAt = now
		m.UpdatedAt = now
		m.LastAccessedAt = now
		_, err = tx.ExecContext(ctx,
			`INSERT INTO memories(id, user_id, category, key, content, tags_json, importance, pinned, source_session_id, created_at, updated_at, last_accessed_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			m.ID, m.UserID, m.Category, m.Key, m.Content, tagsJSON, m.Importance, pinInt, m.SourceSessionID, now, now, now)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO memories_fts(memory_id, user_id, key, content, tags_json) VALUES(?, ?, ?, ?, ?)`,
			m.ID, m.UserID, m.Key, m.Content, tagsJSON)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		result = m
		return nil
	})
	return result, err
}

// SetPinned toggles the pinned flag for a user's memory.
func (s *Store) SetPinned(ctx context.Context, userID int64, memoryID string, pinned bool) error {
	p := 0
	if pinned {
		p = 1
	}
	res, err := s.db.Exec(ctx, `UPDATE memories SET pinned = ?, updated_at = ? WHERE id = ? AND user_id = ?`, p, store.NowRFC3339(), memoryID, userID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// Delete removes a memory strictly scoped to userID.
func (s *Store) Delete(ctx context.Context, userID int64, memoryID string) error {
	return s.db.WithWriteLock(func() error {
		tx, err := s.db.SQL().BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM memories WHERE id = ? AND user_id = ?`, memoryID, userID)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			_ = tx.Rollback()
			return sql.ErrNoRows
		}
		_, _ = tx.ExecContext(ctx, `DELETE FROM memories_fts WHERE memory_id = ?`, memoryID)
		return tx.Commit()
	})
}

// List returns memories for userID ordered by pinned, importance, updated_at.
func (s *Store) List(ctx context.Context, userID int64, category string, limit int) ([]Memory, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if strings.TrimSpace(category) != "" {
		rows, err = s.db.SQL().QueryContext(ctx,
			`SELECT id, user_id, category, key, content, tags_json, importance, pinned, source_session_id, created_at, updated_at, last_accessed_at
			 FROM memories WHERE user_id = ? AND category = ?
			 ORDER BY pinned DESC, importance DESC, updated_at DESC LIMIT ?`, userID, category, limit)
	} else {
		rows, err = s.db.SQL().QueryContext(ctx,
			`SELECT id, user_id, category, key, content, tags_json, importance, pinned, source_session_id, created_at, updated_at, last_accessed_at
			 FROM memories WHERE user_id = ?
			 ORDER BY pinned DESC, importance DESC, updated_at DESC LIMIT ?`, userID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMemories(rows)
}

// ListPinned returns all pinned and profile memories for prompt injection.
func (s *Store) ListPinned(ctx context.Context, userID int64, limit int) ([]Memory, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.SQL().QueryContext(ctx,
		`SELECT id, user_id, category, key, content, tags_json, importance, pinned, source_session_id, created_at, updated_at, last_accessed_at
		 FROM memories WHERE user_id = ? AND (pinned = 1 OR category = 'profile')
		 ORDER BY pinned DESC, importance DESC, updated_at DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMemories(rows)
}

// SanitizeFTSQuery converts arbitrary user text into a safe FTS5 OR-token query.
func SanitizeFTSQuery(raw string) string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tok := strings.ToLower(cur.String())
			// Exclude FTS5 reserved operators.
			if tok != "and" && tok != "or" && tok != "not" && tok != "near" {
				tokens = append(tokens, `"`+tok+`"`)
			}
			cur.Reset()
		}
	}
	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	if len(tokens) == 0 {
		return ""
	}
	if len(tokens) > 12 {
		tokens = tokens[:12]
	}
	return strings.Join(tokens, " OR ")
}

// Search performs FTS5 BM25 search strictly isolated to userID.
func (s *Store) Search(ctx context.Context, userID int64, query string, limit int) ([]Memory, error) {
	if limit <= 0 || limit > 50 {
		limit = 8
	}
	sanitized := SanitizeFTSQuery(query)
	if sanitized == "" {
		return s.List(ctx, userID, "", limit)
	}
	rows, err := s.db.SQL().QueryContext(ctx,
		`SELECT m.id, m.user_id, m.category, m.key, m.content, m.tags_json, m.importance, m.pinned, m.source_session_id, m.created_at, m.updated_at, m.last_accessed_at
		 FROM memories_fts f
		 JOIN memories m ON m.id = f.memory_id
		 WHERE f.user_id = ? AND m.user_id = ? AND memories_fts MATCH ?
		 ORDER BY bm25(memories_fts), m.importance DESC
		 LIMIT ?`, userID, userID, sanitized, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMemories(rows)
}

func scanMemories(rows *sql.Rows) ([]Memory, error) {
	out := make([]Memory, 0)
	for rows.Next() {
		var m Memory
		var tagsJSON string
		var pin int
		if err := rows.Scan(&m.ID, &m.UserID, &m.Category, &m.Key, &m.Content, &tagsJSON, &m.Importance, &pin, &m.SourceSessionID, &m.CreatedAt, &m.UpdatedAt, &m.LastAccessedAt); err != nil {
			return nil, err
		}
		m.Pinned = pin == 1
		_ = json.Unmarshal([]byte(tagsJSON), &m.Tags)
		if m.Tags == nil {
			m.Tags = []string{}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
