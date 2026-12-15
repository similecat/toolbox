package memory

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"mineclaw/internal/store"
)

func TestMemoryFTS5IsolationDedupAndRollingSummary(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mc.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	st := NewStore(db)
	ctx := context.Background()

	// 1. Save and retrieve via FTS5.
	m1, err := st.Upsert(ctx, Memory{
		UserID:   1,
		Category: "profile",
		Key:      "report_style",
		Content:  "I prefer concise bullet-point reports",
		Pinned:   true,
	})
	if err != nil {
		t.Fatalf("Upsert m1: %v", err)
	}
	_, err = st.Upsert(ctx, Memory{
		UserID:   2,
		Category: "fact",
		Key:      "secret_b",
		Content:  "User B concise bullet-point private note",
	})
	if err != nil {
		t.Fatalf("Upsert user 2: %v", err)
	}

	hits, err := st.Search(ctx, 1, "bullet-point reports", 8)
	if err != nil || len(hits) != 1 || hits[0].ID != m1.ID {
		t.Fatalf("expected 1 hit for user 1, got %+v err=%v", hits, err)
	}

	// 2. Deduplication by (user_id, key).
	m1Updated, err := st.Upsert(ctx, Memory{
		UserID:   1,
		Category: "profile",
		Key:      "report_style",
		Content:  "I prefer ultra-concise bullet-point reports with tables",
		Pinned:   true,
	})
	if err != nil || m1Updated.ID != m1.ID {
		t.Fatalf("expected same ID on key upsert, got %s vs %s err=%v", m1Updated.ID, m1.ID, err)
	}
	allUser1, _ := st.List(ctx, 1, "", 50)
	if len(allUser1) != 1 {
		t.Fatalf("expected 1 deduplicated memory, got %d", len(allUser1))
	}

	// 3. Special FTS5 syntax characters must not error.
	if _, err := st.Search(ctx, 1, `"(unbalanced * NEAR/5 "quoted")`, 8); err != nil {
		t.Fatalf("FTS5 sanitization failed: %v", err)
	}

	// 4. Empty or oversized content rejected.
	if _, err := st.Upsert(ctx, Memory{UserID: 1, Content: "   "}); err == nil {
		t.Fatal("expected error for empty content")
	}
	if _, err := st.Upsert(ctx, Memory{UserID: 1, Content: strings.Repeat("a", MaxMemoryBytes+1)}); err == nil {
		t.Fatal("expected error for oversized content")
	}

	// 5. Rolling session summary when >40 messages.
	now := store.NowRFC3339()
	_, _ = db.Exec(ctx, `INSERT INTO sessions(id, user_id, title, created_at, updated_at) VALUES('s1', 1, 'Long', ?, ?)`, now, now)
	for i := 1; i <= 45; i++ {
		_, _ = db.Exec(ctx, `INSERT INTO messages(session_id, user_id, role, content, created_at) VALUES('s1', 1, 'user', ?, ?)`,
			fmt.Sprintf("turn %d content", i), now)
	}
	sum, err := st.MaybeCompressSession(ctx, nil, "", 1, "s1", 40, 16)
	if err != nil || sum == nil || sum.SummaryText == "" || sum.LastMsgID == 0 {
		t.Fatalf("expected rolling summary, got %+v err=%v", sum, err)
	}
}
