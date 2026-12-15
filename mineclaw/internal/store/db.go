package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations.sql
var initialMigrationSQL string

const CurrentSchemaVersion = 1

// DB wraps a SQLite WAL database connection pool with serialized write safety.
type DB struct {
	sqlDB   *sql.DB
	path    string
	writeMu sync.Mutex
}

// Open opens (or creates) the SQLite database in WAL mode and applies versioned migrations.
func Open(dbPath string) (*DB, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("store: database path is required")
	}
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("store: create data dir %q: %w", dir, err)
	}
	// Verify directory is writable by testing a temp file.
	probe, err := os.CreateTemp(dir, ".mineclaw-probe-*")
	if err != nil {
		return nil, fmt.Errorf("store: data dir %q is not writable: %w", dir, err)
	}
	probeName := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probeName)

	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)", filepath.ToSlash(dbPath))
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite %q: %w", dbPath, err)
	}
	// SQLite WAL works best with a single writer connection in modernc.org/sqlite
	// or bounded connections + mutex to avoid SQLITE_BUSY under high concurrency.
	sqlDB.SetMaxOpenConns(4)
	sqlDB.SetMaxIdleConns(4)
	sqlDB.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("store: ping sqlite %q: %w", dbPath, err)
	}

	// Ensure PRAGMAs are active on the connection.
	pragmas := []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA foreign_keys=ON",
		"PRAGMA busy_timeout=5000",
		"PRAGMA synchronous=NORMAL",
	}
	for _, p := range pragmas {
		if _, err := sqlDB.ExecContext(ctx, p); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("store: exec %q: %w", p, err)
		}
	}

	d := &DB{sqlDB: sqlDB, path: dbPath}
	if err := d.migrate(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return d, nil
}

// SQL returns the underlying *sql.DB for read queries.
func (d *DB) SQL() *sql.DB {
	return d.sqlDB
}

// Path returns the SQLite database file path.
func (d *DB) Path() string {
	return d.path
}

// Close closes the database cleanly.
func (d *DB) Close() error {
	if d == nil || d.sqlDB == nil {
		return nil
	}
	return d.sqlDB.Close()
}

// WithWriteLock serializes multi-statement or concurrent writes to prevent SQLITE_BUSY.
func (d *DB) WithWriteLock(fn func() error) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	return fn()
}

// Exec executes a write statement under the write lock.
func (d *DB) Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	return d.sqlDB.ExecContext(ctx, query, args...)
}

// SchemaVersion returns the highest applied migration version.
func (d *DB) SchemaVersion(ctx context.Context) (int, error) {
	var v sql.NullInt64
	err := d.sqlDB.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&v)
	if err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return int(v.Int64), nil
}

func (d *DB) migrate(ctx context.Context) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	if _, err := d.sqlDB.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("store: ensure schema_migrations: %w", err)
	}

	var count int
	if err := d.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, CurrentSchemaVersion).Scan(&count); err != nil {
		return fmt.Errorf("store: check schema version: %w", err)
	}
	if count > 0 {
		return nil
	}

	tx, err := d.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin migration tx: %w", err)
	}
	if _, err := tx.ExecContext(ctx, initialMigrationSQL); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("store: apply migration v%d: %w", CurrentSchemaVersion, err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO schema_migrations(version, applied_at) VALUES(?, ?)`, CurrentSchemaVersion, now); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("store: record migration v%d: %w", CurrentSchemaVersion, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit migration v%d: %w", CurrentSchemaVersion, err)
	}
	return nil
}

// NowRFC3339 returns the current UTC time formatted as RFC3339.
func NowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}
