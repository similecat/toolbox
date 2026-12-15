package reports

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"mineclaw/internal/store"
)

func TestReportsGenerationSanitizationAndIsolation(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	st := NewStore(db)
	ctx := context.Background()

	md := "# Daily News\n\n- Item 1 [Link](https://example.com)\n\n| Ticker | Signal |\n|---|---|\n| NVDA | BUY |\n\n<script>alert(1)</script><img src=x onerror=alert(2)>"
	rep, err := st.Create(ctx, Report{
		UserID:         1,
		JobID:          "job-1",
		Title:          "Morning Report",
		ReportType:     "news",
		MarkdownBody:   md,
		StructuredData: map[string]any{"signal": "BUY", "price": 142.5},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Sanitization: no raw <script> or onerror= attribute; headings, table, link preserved.
	if strings.Contains(rep.HTMLBody, "<script>") || strings.Contains(rep.HTMLBody, "<img src=x") {
		t.Fatalf("unsafe HTML not escaped: %s", rep.HTMLBody)
	}
	if !strings.Contains(rep.HTMLBody, "<h1") || !strings.Contains(rep.HTMLBody, "<table") || !strings.Contains(rep.HTMLBody, `href="https://example.com"`) {
		t.Fatalf("expected markdown structures in HTML: %s", rep.HTMLBody)
	}

	// GetLatestByJob returns structured data for diffing.
	latest, err := st.GetLatestByJob(ctx, "job-1")
	if err != nil || latest == nil || latest.StructuredData["signal"] != "BUY" {
		t.Fatalf("GetLatestByJob failed: %+v err=%v", latest, err)
	}

	// Negative: User 2 receives ErrForbidden.
	if _, err := st.Get(ctx, 2, false, rep.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for user 2, got %v", err)
	}
	// Negative: Nonexistent report returns ErrNotFound.
	if _, err := st.Get(ctx, 1, false, "rep_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}
