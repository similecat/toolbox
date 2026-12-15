package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mineclaw/internal/mesh"
	"mineclaw/internal/notify"
	"mineclaw/internal/reports"
	"mineclaw/internal/store"
)

func TestSchedulerOnceCronOnChangeRetryCancelAndCheckpointResume(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "mc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var notifMu sync.Mutex
	var notifs []notify.WebPushPayload
	tbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/services/register":
			_ = json.NewEncoder(w).Encode(map[string]any{"worker_lease_token": "l1"})
		case "/api/mineclaw/worker/notify":
			var p notify.WebPushPayload
			_ = json.NewDecoder(r.Body).Decode(&p)
			notifMu.Lock()
			notifs = append(notifs, p)
			notifMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer tbSrv.Close()
	rt, _ := mesh.NewRuntime(mesh.RuntimeConfig{ServerURL: tbSrv.URL, APIKey: "k", WorkerID: "mc-sched"})
	_ = rt.Register(context.Background())

	repSt := reports.NewStore(db)
	notifier := notify.NewRouter(db, nil, nil, notify.NewWebPusher(rt))

	// 1. Timezone-aware cron test (Asia/Shanghai & America/New_York DST)
	shNext, err := ComputeNextRun("0 8 * * *", "Asia/Shanghai", time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Shanghai cron failed: %v", err)
	}
	// 08:00 Asia/Shanghai == 00:00 UTC next day (since 00:00 UTC is already 08:00 Shanghai)
	if shNext.In(mustLoc("Asia/Shanghai")).Hour() != 8 {
		t.Fatalf("expected 08:00 Asia/Shanghai, got %v", shNext.In(mustLoc("Asia/Shanghai")))
	}
	nyNext, err := ComputeNextRun("0 9 * * *", "America/New_York", time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC))
	if err != nil || nyNext.In(mustLoc("America/New_York")).Hour() != 9 {
		t.Fatalf("NY DST cron failed: %v err=%v", nyNext, err)
	}

	// 2. Negative: invalid cron & past timestamp rejected at creation
	s := NewScheduler(db, repSt, notifier, nil, nil)
	s.tickEvery = 50 * time.Millisecond
	ctx := context.Background()
	if _, err := s.Create(ctx, Job{UserID: 1, Name: "bad", Kind: "repeat", ScheduleExpr: "not a cron"}); err == nil {
		t.Fatal("expected error for invalid cron")
	}
	if _, err := s.Create(ctx, Job{UserID: 1, Name: "past", Kind: "once", NextRunAt: time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339)}); err == nil {
		t.Fatal("expected error for past timestamp")
	}

	// 3. Test once job, on_change signal flip, retry_after -> max_retries failure, and cancel
	var signalStep atomic.Int32
	var retryHits atomic.Int32
	cancelStarted := make(chan struct{}, 1)
	cancelObserved := make(chan struct{}, 1)

	s.SetRunner(func(rctx context.Context, j *Job, save CheckpointSaver) (*RunResult, error) {
		switch j.Name {
		case "once-job":
			return &RunResult{Summary: "Once fired!", MarkdownBody: "# Done"}, nil
		case "nvda-signal":
			step := signalStep.Add(1)
			sig := "HOLD"
			if step >= 2 {
				sig = "BUY"
			}
			prev, _ := j.State["last_signal"].(string)
			changed := prev != "" && prev != sig
			return &RunResult{
				Summary:  "NVDA " + sig,
				Changed:  changed,
				Urgent:   changed,
				NewState: map[string]any{"last_signal": sig},
			}, nil
		case "lottery-retry":
			retryHits.Add(1)
			return &RunResult{Summary: "Results not published yet", RetryAfter: 50 * time.Millisecond}, nil
		case "slow-cancel":
			cancelStarted <- struct{}{}
			<-rctx.Done()
			cancelObserved <- struct{}{}
			return nil, rctx.Err()
		}
		return &RunResult{Summary: "ok"}, nil
	})

	s.Start(ctx)

	// Once job 100ms in future
	onceJob, err := s.Create(ctx, Job{
		UserID: 1, Name: "once-job", Kind: "once",
		NextRunAt: time.Now().UTC().Add(100 * time.Millisecond).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, func() bool {
		j, _ := s.GetRaw(ctx, onceJob.ID)
		return j != nil && j.Status == "completed"
	})
	runs, _ := s.ListRuns(ctx, onceJob.ID, 5)
	if len(runs) != 1 || runs[0].ReportID == "" {
		t.Fatalf("expected 1 completed run with report, got %+v", runs)
	}

	// on_change job: run 1 (HOLD -> HOLD, no notify), run 2 (HOLD -> BUY, notify!)
	nvdaJob, _ := s.Create(ctx, Job{
		UserID: 1, Name: "nvda-signal", Kind: "repeat", ScheduleExpr: "every 1s",
		NotifyPolicy: "on_change", State: map[string]any{"last_signal": "HOLD"},
	})
	// Force immediate due for run 1
	_, _ = db.Exec(ctx, `UPDATE scheduled_jobs SET next_run_at = ? WHERE id = ?`, time.Now().UTC().Add(-time.Second).Format(time.RFC3339), nvdaJob.ID)
	waitUntil(t, 2*time.Second, func() bool { return signalStep.Load() >= 1 })
	time.Sleep(100 * time.Millisecond)
	notifMu.Lock()
	countAfterHold := countNotifsByTitle(notifs, "nvda-signal")
	notifMu.Unlock()
	if countAfterHold != 0 {
		t.Fatalf("expected 0 notifications when signal unchanged (HOLD->HOLD), got %d", countAfterHold)
	}
	// Force immediate due for run 2 (HOLD -> BUY)
	_, _ = db.Exec(ctx, `UPDATE scheduled_jobs SET next_run_at = ? WHERE id = ?`, time.Now().UTC().Add(-time.Second).Format(time.RFC3339), nvdaJob.ID)
	waitUntil(t, 2*time.Second, func() bool {
		notifMu.Lock()
		defer notifMu.Unlock()
		return countNotifsByTitle(notifs, "nvda-signal") == 1
	})
	_ = s.Cancel(ctx, 1, false, nvdaJob.ID)

	// Retry-after hitting max_retries -> failed + error notification
	lotJob, _ := s.Create(ctx, Job{
		UserID: 1, Name: "lottery-retry", Kind: "once",
		NextRunAt: time.Now().UTC().Add(50 * time.Millisecond).Format(time.RFC3339), MaxRetries: 2,
	})
	waitUntil(t, 3*time.Second, func() bool {
		j, _ := s.GetRaw(ctx, lotJob.ID)
		return j != nil && j.Status == "failed"
	})

	// Cancel running job promptly
	slowJob, _ := s.Create(ctx, Job{UserID: 1, Name: "slow-cancel", Kind: "long_running"})
	<-cancelStarted
	if err := s.Cancel(ctx, 1, false, slowJob.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelObserved:
	case <-time.After(1 * time.Second):
		t.Fatal("running job context was not cancelled promptly")
	}
	s.Stop()

	// 4. Long-running checkpoint + simulated restart resume without duplicating chapters 1..3
	var written []int
	var wMu sync.Mutex
	s1 := NewScheduler(db, repSt, notifier, func(rctx context.Context, j *Job, save CheckpointSaver) (*RunResult, error) {
		startCh := 1
		if f, ok := j.State["last_chapter"].(float64); ok {
			startCh = int(f) + 1
		}
		for ch := startCh; ch <= 5; ch++ {
			wMu.Lock()
			written = append(written, ch)
			wMu.Unlock()
			_ = save(map[string]any{"last_chapter": float64(ch)}, "chapter")
			if ch == 3 && startCh == 1 {
				// Simulate abrupt process crash after chapter 3
				<-rctx.Done()
				return nil, rctx.Err()
			}
		}
		return &RunResult{Summary: "Novel finished", NewState: map[string]any{"last_chapter": float64(5)}}, nil
	}, nil)
	s1.tickEvery = 30 * time.Millisecond
	novelJob, _ := s1.Create(ctx, Job{UserID: 1, Name: "novel-job", Kind: "long_running"})
	s1.Start(ctx)
	waitUntil(t, 2*time.Second, func() bool {
		wMu.Lock()
		defer wMu.Unlock()
		return len(written) == 3
	})
	// Stop simulates process restart while status is still 'running'
	s1.Stop()

	// New scheduler instance starts up -> resumes from chapter 4..5
	s2 := NewScheduler(db, repSt, notifier, func(rctx context.Context, j *Job, save CheckpointSaver) (*RunResult, error) {
		startCh := 1
		if f, ok := j.State["last_chapter"].(float64); ok {
			startCh = int(f) + 1
		}
		for ch := startCh; ch <= 5; ch++ {
			wMu.Lock()
			written = append(written, ch)
			wMu.Unlock()
			_ = save(map[string]any{"last_chapter": float64(ch)}, "chapter")
		}
		return &RunResult{Summary: "Novel finished", NewState: map[string]any{"last_chapter": float64(5)}}, nil
	}, nil)
	s2.tickEvery = 30 * time.Millisecond
	s2.Start(ctx)
	waitUntil(t, 2*time.Second, func() bool {
		j, _ := s2.GetRaw(ctx, novelJob.ID)
		return j != nil && j.Status == "completed"
	})
	s2.Stop()

	wMu.Lock()
	defer wMu.Unlock()
	if len(written) != 5 || written[0] != 1 || written[3] != 4 || written[4] != 5 {
		t.Fatalf("expected chapters [1 2 3 4 5] with no duplicates, got %v", written)
	}
}

func mustLoc(name string) *time.Location {
	l, _ := time.LoadLocation(name)
	return l
}

func countNotifsByTitle(list []notify.WebPushPayload, title string) int {
	n := 0
	for _, x := range list {
		if x.Title == title {
			n++
		}
	}
	return n
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("condition not satisfied within %v", timeout)
}
