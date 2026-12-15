package scheduler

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
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"mineclaw/internal/notify"
	"mineclaw/internal/reports"
	"mineclaw/internal/store"
)

// Job represents a persistent scheduled or long-running job.
type Job struct {
	ID             string         `json:"id"`
	UserID         int64          `json:"user_id"`
	UserEmail      string         `json:"user_email,omitempty"`
	SessionID      string         `json:"session_id,omitempty"`
	Name           string         `json:"name"`
	Kind           string         `json:"kind"` // long_running, once, repeat
	ScheduleExpr   string         `json:"schedule_expr"`
	Timezone       string         `json:"timezone"`
	NextRunAt      string         `json:"next_run_at"`
	Status         string         `json:"status"` // active, running, paused, completed, failed, cancelled
	Payload        map[string]any `json:"payload"`
	State          map[string]any `json:"state"`
	NotifyPolicy   string         `json:"notify_policy"` // always, on_change, on_error, silent
	NotifyChannels []string       `json:"notify_channels"`
	MaxRetries     int            `json:"max_retries"`
	RetryCount     int            `json:"retry_count"`
	ProgressText   string         `json:"progress_text,omitempty"`
	CreatedAt      string         `json:"created_at"`
	UpdatedAt      string         `json:"updated_at"`
}

// JobRun records a single execution attempt of a Job.
type JobRun struct {
	ID            string   `json:"id"`
	JobID         string   `json:"job_id"`
	UserID        int64    `json:"user_id"`
	StartedAt     string   `json:"started_at"`
	FinishedAt    string   `json:"finished_at,omitempty"`
	Status        string   `json:"status"` // running, completed, retrying, failed, cancelled
	OutputSummary string   `json:"output_summary,omitempty"`
	ReportID      string   `json:"report_id,omitempty"`
	ArtifactIDs   []string `json:"artifact_ids,omitempty"`
	Error         string   `json:"error,omitempty"`
}

// RunResult is returned by a JobRunner to update state, signal changes, reports, or request retry_after.
type RunResult struct {
	Summary        string
	MarkdownBody   string
	ReportType     string
	StructuredData map[string]any
	NewState       map[string]any
	Changed        bool
	Urgent         bool
	ArtifactIDs    []string
	RetryAfter     time.Duration
	ProgressText   string
}

// CheckpointSaver lets long-running jobs persist incremental state & progress so they survive restarts.
type CheckpointSaver func(state map[string]any, progress string) error

// JobRunner executes a job payload.
type JobRunner func(ctx context.Context, job *Job, saveCheckpoint CheckpointSaver) (*RunResult, error)

// Scheduler manages persistent once, repeat, and long_running jobs.
type Scheduler struct {
	db         *store.DB
	reportSt   *reports.Store
	notifier   *notify.Router
	runner     JobRunner
	logger     *slog.Logger
	tickEvery  time.Duration
	maxWorkers int

	mu       sync.Mutex
	running  map[string]context.CancelFunc
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	sem      chan struct{}
}

// NewScheduler creates a new SQLite-backed Scheduler.
func NewScheduler(db *store.DB, reportSt *reports.Store, notifier *notify.Router, runner JobRunner, logger *slog.Logger) *Scheduler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Scheduler{
		db:         db,
		reportSt:   reportSt,
		notifier:   notifier,
		runner:     runner,
		logger:     logger,
		tickEvery:  time.Second,
		maxWorkers: 6,
		running:    make(map[string]context.CancelFunc),
		sem:        make(chan struct{}, 6),
	}
}

// SetRunner attaches or replaces the job execution callback.
func (s *Scheduler) SetRunner(fn JobRunner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runner = fn
}

func newJobID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

// ComputeNextRun computes the next UTC run time for a repeat schedule ("every 1h" or 5-field cron) in timezone.
func ComputeNextRun(expr, tzName string, from time.Time) (time.Time, error) {
	expr = strings.TrimSpace(expr)
	if tzName == "" {
		tzName = "UTC"
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid timezone %q: %w", tzName, err)
	}
	localFrom := from.In(loc)

	if strings.HasPrefix(strings.ToLower(expr), "every ") {
		durStr := strings.TrimSpace(expr[6:])
		d, err := time.ParseDuration(durStr)
		if err != nil || d < time.Second {
			return time.Time{}, fmt.Errorf("invalid interval expression %q (minimum 1s)", expr)
		}
		return localFrom.Add(d).UTC(), nil
	}

	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
	sched, err := parser.Parse(expr)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid cron expression %q: %w", expr, err)
	}
	return sched.Next(localFrom).UTC(), nil
}

// Create validates and persists a new scheduled or long-running job.
func (s *Scheduler) Create(ctx context.Context, job Job) (*Job, error) {
	job.Name = strings.TrimSpace(job.Name)
	if job.Name == "" {
		return nil, errors.New("job name is required")
	}
	job.Kind = strings.ToLower(strings.TrimSpace(job.Kind))
	if job.Timezone == "" {
		job.Timezone = "UTC"
	}
	if _, err := time.LoadLocation(job.Timezone); err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", job.Timezone, err)
	}
	if job.NotifyPolicy == "" {
		job.NotifyPolicy = "always"
	}
	if len(job.NotifyChannels) == 0 {
		job.NotifyChannels = []string{"web"}
	}
	if job.MaxRetries <= 0 {
		job.MaxRetries = 3
	}
	if job.Payload == nil {
		job.Payload = map[string]any{}
	}
	if job.State == nil {
		job.State = map[string]any{}
	}

	now := time.Now().UTC()
	switch job.Kind {
	case "long_running":
		job.NextRunAt = now.Format(time.RFC3339)
		job.Status = "active"
	case "once":
		runAt, err := time.Parse(time.RFC3339, strings.TrimSpace(job.NextRunAt))
		if err != nil {
			// Also accept RFC3339 in schedule_expr
			runAt, err = time.Parse(time.RFC3339, strings.TrimSpace(job.ScheduleExpr))
			if err != nil {
				return nil, fmt.Errorf("once job requires RFC3339 timestamp in next_run_at/schedule_expr: %w", err)
			}
		}
		if runAt.Before(now.Add(-5 * time.Second)) {
			return nil, fmt.Errorf("once job timestamp %s is in the past", runAt.Format(time.RFC3339))
		}
		job.NextRunAt = runAt.UTC().Format(time.RFC3339)
		job.Status = "active"
	case "repeat":
		next, err := ComputeNextRun(job.ScheduleExpr, job.Timezone, now)
		if err != nil {
			return nil, err
		}
		job.NextRunAt = next.Format(time.RFC3339)
		job.Status = "active"
	default:
		return nil, fmt.Errorf("unsupported job kind %q (must be long_running, once, or repeat)", job.Kind)
	}

	if job.ID == "" {
		job.ID = newJobID("job")
	}
	ts := now.Format(time.RFC3339)
	job.CreatedAt = ts
	job.UpdatedAt = ts

	pJSON, _ := json.Marshal(job.Payload)
	sJSON, _ := json.Marshal(job.State)
	cJSON, _ := json.Marshal(job.NotifyChannels)

	_, err := s.db.Exec(ctx,
		`INSERT INTO scheduled_jobs(id, user_id, user_email, session_id, name, kind, schedule_expr, timezone, next_run_at, status, payload_json, state_json, notify_policy, notify_channels_json, max_retries, retry_count, progress_text, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		job.ID, job.UserID, job.UserEmail, job.SessionID, job.Name, job.Kind, job.ScheduleExpr, job.Timezone, job.NextRunAt, job.Status,
		string(pJSON), string(sJSON), job.NotifyPolicy, string(cJSON), job.MaxRetries, 0, job.ProgressText, job.CreatedAt, job.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &job, nil
}

// Start resumes any interrupted long_running jobs and starts the 1-second tick loop.
func (s *Scheduler) Start(parentCtx context.Context) {
	ctx, cancel := context.WithCancel(parentCtx)
	s.cancel = cancel

	// Reset any jobs left in "running" state from an abrupt restart so they resume cleanly from checkpoint.
	_, _ = s.db.Exec(ctx,
		`UPDATE scheduled_jobs SET status = 'active', next_run_at = ?, updated_at = ? WHERE status = 'running'`,
		store.NowRFC3339(), store.NowRFC3339())

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(s.tickEvery)
		defer ticker.Stop()
		// Immediate first tick
		s.tick(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.tick(ctx)
			}
		}
	}()
}

// Stop stops the scheduler loop and cancels active job contexts cleanly.
func (s *Scheduler) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Lock()
	for _, c := range s.running {
		c()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *Scheduler) tick(ctx context.Context) {
	nowStr := time.Now().UTC().Format(time.RFC3339)
	rows, err := s.db.SQL().QueryContext(ctx,
		`SELECT id FROM scheduled_jobs WHERE status = 'active' AND next_run_at != '' AND next_run_at <= ? ORDER BY next_run_at ASC LIMIT 8`,
		nowStr)
	if err != nil {
		return
	}
	var dueIDs []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			dueIDs = append(dueIDs, id)
		}
	}
	_ = rows.Close()

	for _, id := range dueIDs {
		job, claimed := s.claimJob(ctx, id)
		if !claimed || job == nil {
			continue
		}
		select {
		case s.sem <- struct{}{}:
		default:
			// Worker pool full; revert to active for next tick.
			_, _ = s.db.Exec(ctx, `UPDATE scheduled_jobs SET status = 'active', updated_at = ? WHERE id = ? AND status = 'running'`, store.NowRFC3339(), id)
			continue
		}
		s.wg.Add(1)
		go func(j *Job) {
			defer s.wg.Done()
			defer func() { <-s.sem }()
			s.executeJob(ctx, j)
		}(job)
	}
}

func (s *Scheduler) claimJob(ctx context.Context, id string) (*Job, bool) {
	res, err := s.db.Exec(ctx,
		`UPDATE scheduled_jobs SET status = 'running', updated_at = ? WHERE id = ? AND status = 'active'`,
		store.NowRFC3339(), id)
	if err != nil {
		return nil, false
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, false
	}
	job, err := s.GetRaw(ctx, id)
	if err != nil {
		return nil, false
	}
	return job, true
}

// Pause pauses an active job.
func (s *Scheduler) Pause(ctx context.Context, userID int64, isAdmin bool, id string) error {
	job, err := s.Get(ctx, userID, isAdmin, id)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `UPDATE scheduled_jobs SET status = 'paused', updated_at = ? WHERE id = ?`, store.NowRFC3339(), job.ID)
	return err
}

// Resume resumes a paused job.
func (s *Scheduler) Resume(ctx context.Context, userID int64, isAdmin bool, id string) error {
	job, err := s.Get(ctx, userID, isAdmin, id)
	if err != nil {
		return err
	}
	next := job.NextRunAt
	if job.Kind == "repeat" {
		if t, err := ComputeNextRun(job.ScheduleExpr, job.Timezone, time.Now().UTC()); err == nil {
			next = t.Format(time.RFC3339)
		}
	} else if job.Kind == "long_running" {
		next = store.NowRFC3339()
	}
	_, err = s.db.Exec(ctx, `UPDATE scheduled_jobs SET status = 'active', next_run_at = ?, updated_at = ? WHERE id = ?`, next, store.NowRFC3339(), job.ID)
	return err
}

// Cancel cancels a job (and its live context if currently executing).
func (s *Scheduler) Cancel(ctx context.Context, userID int64, isAdmin bool, id string) error {
	job, err := s.Get(ctx, userID, isAdmin, id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if cancelFn, ok := s.running[job.ID]; ok {
		cancelFn()
	}
	s.mu.Unlock()
	_, err = s.db.Exec(ctx, `UPDATE scheduled_jobs SET status = 'cancelled', updated_at = ? WHERE id = ?`, store.NowRFC3339(), job.ID)
	return err
}

// Delete removes a job and its run history.
func (s *Scheduler) Delete(ctx context.Context, userID int64, isAdmin bool, id string) error {
	_ = s.Cancel(ctx, userID, isAdmin, id)
	job, err := s.Get(ctx, userID, isAdmin, id)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `DELETE FROM scheduled_jobs WHERE id = ?`, job.ID)
	return err
}

// Get fetches a job enforcing user ownership.
func (s *Scheduler) Get(ctx context.Context, userID int64, isAdmin bool, id string) (*Job, error) {
	j, err := s.GetRaw(ctx, id)
	if err != nil {
		return nil, err
	}
	if !isAdmin && j.UserID != userID {
		return nil, errors.New("forbidden: job belongs to another user")
	}
	return j, nil
}

// GetRaw fetches a job by ID without ownership check (internal use).
func (s *Scheduler) GetRaw(ctx context.Context, id string) (*Job, error) {
	row := s.db.SQL().QueryRowContext(ctx,
		`SELECT id, user_id, user_email, session_id, name, kind, schedule_expr, timezone, next_run_at, status, payload_json, state_json, notify_policy, notify_channels_json, max_retries, retry_count, progress_text, created_at, updated_at
		 FROM scheduled_jobs WHERE id = ?`, id)
	return scanJobRow(row)
}

// List returns jobs for userID.
func (s *Scheduler) List(ctx context.Context, userID int64, limit int) ([]Job, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.db.SQL().QueryContext(ctx,
		`SELECT id, user_id, user_email, session_id, name, kind, schedule_expr, timezone, next_run_at, status, payload_json, state_json, notify_policy, notify_channels_json, max_retries, retry_count, progress_text, created_at, updated_at
		 FROM scheduled_jobs WHERE user_id = ? ORDER BY updated_at DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Job, 0)
	for rows.Next() {
		j, err := scanJobRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// ListRuns returns recent execution runs for jobID.
func (s *Scheduler) ListRuns(ctx context.Context, jobID string, limit int) ([]JobRun, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	rows, err := s.db.SQL().QueryContext(ctx,
		`SELECT id, job_id, user_id, started_at, finished_at, status, output_summary, report_id, artifact_ids_json, error
		 FROM job_runs WHERE job_id = ? ORDER BY started_at DESC LIMIT ?`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]JobRun, 0)
	for rows.Next() {
		var r JobRun
		var aidsJSON string
		if err := rows.Scan(&r.ID, &r.JobID, &r.UserID, &r.StartedAt, &r.FinishedAt, &r.Status, &r.OutputSummary, &r.ReportID, &aidsJSON, &r.Error); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(aidsJSON), &r.ArtifactIDs)
		out = append(out, r)
	}
	return out, rows.Err()
}

func scanJobRow(row *sql.Row) (*Job, error) {
	var j Job
	var pJSON, sJSON, cJSON string
	err := row.Scan(&j.ID, &j.UserID, &j.UserEmail, &j.SessionID, &j.Name, &j.Kind, &j.ScheduleExpr, &j.Timezone, &j.NextRunAt, &j.Status,
		&pJSON, &sJSON, &j.NotifyPolicy, &cJSON, &j.MaxRetries, &j.RetryCount, &j.ProgressText, &j.CreatedAt, &j.UpdatedAt)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(pJSON), &j.Payload)
	_ = json.Unmarshal([]byte(sJSON), &j.State)
	_ = json.Unmarshal([]byte(cJSON), &j.NotifyChannels)
	if j.Payload == nil {
		j.Payload = map[string]any{}
	}
	if j.State == nil {
		j.State = map[string]any{}
	}
	return &j, nil
}

func scanJobRows(rows *sql.Rows) (*Job, error) {
	var j Job
	var pJSON, sJSON, cJSON string
	err := rows.Scan(&j.ID, &j.UserID, &j.UserEmail, &j.SessionID, &j.Name, &j.Kind, &j.ScheduleExpr, &j.Timezone, &j.NextRunAt, &j.Status,
		&pJSON, &sJSON, &j.NotifyPolicy, &cJSON, &j.MaxRetries, &j.RetryCount, &j.ProgressText, &j.CreatedAt, &j.UpdatedAt)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(pJSON), &j.Payload)
	_ = json.Unmarshal([]byte(sJSON), &j.State)
	_ = json.Unmarshal([]byte(cJSON), &j.NotifyChannels)
	if j.Payload == nil {
		j.Payload = map[string]any{}
	}
	if j.State == nil {
		j.State = map[string]any{}
	}
	return &j, nil
}
