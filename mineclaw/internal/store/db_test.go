package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestOpenFreshAndIdempotentRestart(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mineclaw.db")

	db1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open fresh failed: %v", err)
	}
	v, err := db1.SchemaVersion(context.Background())
	if err != nil {
		t.Fatalf("SchemaVersion failed: %v", err)
	}
	if v != CurrentSchemaVersion {
		t.Fatalf("expected version %d, got %d", CurrentSchemaVersion, v)
	}

	// Verify WAL mode is active.
	var mode string
	if err := db1.SQL().QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("pragma journal_mode failed: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("expected wal journal_mode, got %q", mode)
	}

	if err := db1.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Restart against existing DB must be idempotent.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open existing failed: %v", err)
	}
	defer db2.Close()

	v2, err := db2.SchemaVersion(context.Background())
	if err != nil || v2 != CurrentSchemaVersion {
		t.Fatalf("expected version %d after restart, got %d (err=%v)", CurrentSchemaVersion, v2, err)
	}
}

func TestConcurrentReadWriteNoBusy(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "mineclaw.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	const workers = 16
	const ops = 25
	var wg sync.WaitGroup
	errCh := make(chan error, workers*ops)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			now := NowRFC3339()
			for i := 0; i < ops; i++ {
				sid := fmt.Sprintf("sess-%d-%d", id, i)
				if _, err := db.Exec(ctx,
					`INSERT INTO sessions(id, user_id, title, created_at, updated_at) VALUES(?, ?, ?, ?, ?)`,
					sid, id, "Test", now, now); err != nil {
					errCh <- err
					return
				}
				if _, err := db.Exec(ctx,
					`INSERT OR REPLACE INTO configs(scope, key, value, is_secret, updated_at) VALUES(?, ?, ?, 0, ?)`,
					fmt.Sprintf("user:%d", id), "user.timezone", "UTC", now); err != nil {
					errCh <- err
					return
				}
				var count int
				if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE user_id = ?`, id).Scan(&count); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent DB error: %v", err)
	}
}

func TestOpenInvalidPath(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("expected error for empty db path")
	}

	// Create a regular file and attempt to use it as a parent directory.
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if _, err := Open(filepath.Join(blocker, "mineclaw.db")); err == nil {
		t.Fatal("expected error when data dir is a file")
	}
}
