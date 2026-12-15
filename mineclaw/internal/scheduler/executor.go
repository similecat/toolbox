package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"mineclaw/internal/notify"
	"mineclaw/internal/reports"
	"mineclaw/internal/store"
)

func (s *Scheduler) executeJob(parentCtx context.Context, job *Job) {
	runCtx, cancel := context.WithCancel(parentCtx)
	s.mu.Lock()
	s.running[job.ID] = cancel
	runner := s.runner
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.running, job.ID)
		s.mu.Unlock()
	}()

	runID := newJobID("run")
	startedAt := store.NowRFC3339()
	_, _ = s.db.Exec(parentCtx,
		`INSERT INTO job_runs(id, job_id, user_id, started_at, status) VALUES(?, ?, ?, ?, 'running')`,
		runID, job.ID, job.UserID, startedAt)

	saveCheckpoint := func(state map[string]any, progress string) error {
		sJSON, _ := json.Marshal(state)
		_, err := s.db.Exec(parentCtx,
			`UPDATE scheduled_jobs SET state_json = ?, progress_text = ?, updated_at = ? WHERE id = ?`,
			string(sJSON), progress, store.NowRFC3339(), job.ID)
		return err
	}

	var res *RunResult
	var err error
	if runner == nil {
		err = fmt.Errorf("scheduler: no job runner registered")
	} else {
		res, err = runner(runCtx, job, saveCheckpoint)
	}

	finishedAt := store.NowRFC3339()

	// Check if job was explicitly cancelled while running.
	if runCtx.Err() != nil {
		cur, gErr := s.GetRaw(parentCtx, job.ID)
		if gErr == nil && cur.Status == "cancelled" {
			_, _ = s.db.Exec(parentCtx,
				`UPDATE job_runs SET finished_at = ?, status = 'cancelled', error = 'cancelled by user' WHERE id = ?`,
				finishedAt, runID)
			return
		}
		// Otherwise parentCtx was cancelled (process shutdown); leave state checkpointed for resume on restart.
		return
	}

	if err != nil {
		s.handleFailure(parentCtx, job, runID, finishedAt, err)
		return
	}
	if res == nil {
		res = &RunResult{Summary: "Completed"}
	}

	// Self-reschedule retry (e.g., lottery results not yet published on web).
	if res.RetryAfter > 0 {
		newRetries := job.RetryCount + 1
		if newRetries > job.MaxRetries {
			s.handleFailure(parentCtx, job, runID, finishedAt, fmt.Errorf("exceeded max_retries (%d): %s", job.MaxRetries, res.Summary))
			return
		}
		nextRun := time.Now().UTC().Add(res.RetryAfter).Format(time.RFC3339)
		_, _ = s.db.Exec(parentCtx,
			`UPDATE job_runs SET finished_at = ?, status = 'retrying', output_summary = ? WHERE id = ?`,
			finishedAt, res.Summary, runID)
		_, _ = s.db.Exec(parentCtx,
			`UPDATE scheduled_jobs SET status = 'active', retry_count = ?, next_run_at = ?, progress_text = ?, updated_at = ? WHERE id = ?`,
			newRetries, nextRun, res.ProgressText, finishedAt, job.ID)
		return
	}

	// Create report if MarkdownBody is present.
	reportID := ""
	htmlBody := ""
	if s.reportSt != nil && res.MarkdownBody != "" {
		firstArt := ""
		if len(res.ArtifactIDs) > 0 {
			firstArt = res.ArtifactIDs[0]
		}
		rep, rErr := s.reportSt.Create(parentCtx, reports.Report{
			UserID:         job.UserID,
			JobID:          job.ID,
			SessionID:      job.SessionID,
			Title:          job.Name,
			ReportType:     res.ReportType,
			MarkdownBody:   res.MarkdownBody,
			StructuredData: res.StructuredData,
			ArtifactID:     firstArt,
		})
		if rErr == nil {
			reportID = rep.ID
			htmlBody = rep.HTMLBody
		}
	}

	// Persist updated state_json and compute next status/run time.
	newState := job.State
	if res.NewState != nil {
		newState = res.NewState
	}
	sJSON, _ := json.Marshal(newState)
	aidsJSON, _ := json.Marshal(res.ArtifactIDs)

	_, _ = s.db.Exec(parentCtx,
		`UPDATE job_runs SET finished_at = ?, status = 'completed', output_summary = ?, report_id = ?, artifact_ids_json = ? WHERE id = ?`,
		finishedAt, res.Summary, reportID, string(aidsJSON), runID)

	nextStatus := "completed"
	nextRunAt := ""
	if job.Kind == "repeat" {
		nextStatus = "active"
		if next, nErr := ComputeNextRun(job.ScheduleExpr, job.Timezone, time.Now().UTC()); nErr == nil {
			nextRunAt = next.Format(time.RFC3339)
		}
	}
	_, _ = s.db.Exec(parentCtx,
		`UPDATE scheduled_jobs SET status = ?, next_run_at = ?, state_json = ?, retry_count = 0, progress_text = ?, updated_at = ? WHERE id = ? AND status = 'running'`,
		nextStatus, nextRunAt, string(sJSON), res.ProgressText, finishedAt, job.ID)

	// Notification policy evaluation.
	shouldNotify := false
	switch job.NotifyPolicy {
	case "always":
		shouldNotify = true
	case "on_change":
		shouldNotify = res.Changed
	case "on_error", "silent":
		shouldNotify = false
	default:
		shouldNotify = true
	}

	if shouldNotify && s.notifier != nil {
		s.notifier.Notify(parentCtx, notify.Request{
			UserID:      job.UserID,
			UserEmail:   job.UserEmail,
			SessionID:   job.SessionID,
			Title:       job.Name,
			Body:        res.Summary,
			HTMLBody:    htmlBody,
			ReportID:    reportID,
			ArtifactIDs: res.ArtifactIDs,
			Channels:    job.NotifyChannels,
			Urgent:      res.Urgent,
		})
	}
}

func (s *Scheduler) handleFailure(ctx context.Context, job *Job, runID, finishedAt string, runErr error) {
	_, _ = s.db.Exec(ctx,
		`UPDATE job_runs SET finished_at = ?, status = 'failed', error = ? WHERE id = ?`,
		finishedAt, runErr.Error(), runID)

	newRetries := job.RetryCount + 1
	if newRetries < job.MaxRetries && job.Kind != "repeat" {
		backoff := time.Duration(newRetries) * 30 * time.Second
		nextRun := time.Now().UTC().Add(backoff).Format(time.RFC3339)
		_, _ = s.db.Exec(ctx,
			`UPDATE scheduled_jobs SET status = 'active', retry_count = ?, next_run_at = ?, updated_at = ? WHERE id = ?`,
			newRetries, nextRun, finishedAt, job.ID)
		return
	}

	finalStatus := "failed"
	nextRunAt := ""
	if job.Kind == "repeat" {
		finalStatus = "active"
		if next, err := ComputeNextRun(job.ScheduleExpr, job.Timezone, time.Now().UTC()); err == nil {
			nextRunAt = next.Format(time.RFC3339)
		}
	}
	_, _ = s.db.Exec(ctx,
		`UPDATE scheduled_jobs SET status = ?, next_run_at = ?, retry_count = ?, updated_at = ? WHERE id = ?`,
		finalStatus, nextRunAt, newRetries, finishedAt, job.ID)

	if s.notifier != nil && job.NotifyPolicy != "silent" {
		s.notifier.Notify(ctx, notify.Request{
			UserID:    job.UserID,
			UserEmail: job.UserEmail,
			SessionID: job.SessionID,
			Title:     fmt.Sprintf("Job Failed: %s", job.Name),
			Body:      fmt.Sprintf("Job %s failed after %d attempts: %s", job.Name, newRetries, runErr.Error()),
			Channels:  job.NotifyChannels,
		})
	}
}
