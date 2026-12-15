package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"

	"mineclaw/internal/artifacts"
	"mineclaw/internal/config"
	"mineclaw/internal/llm"
	"mineclaw/internal/memory"
	"mineclaw/internal/mesh"
	"mineclaw/internal/notify"
	"mineclaw/internal/reports"
	"mineclaw/internal/scheduler"
	"mineclaw/internal/skills"
	"mineclaw/internal/skills/builtins"
	"mineclaw/internal/store"
)

func TestE2EAllFiveSampleUsageScenarios(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "e2e.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Mock Toolbox server capturing web notifications
	var notifMu sync.Mutex
	var webNotifs []notify.WebPushPayload
	tbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/services/register":
			_ = json.NewEncoder(w).Encode(map[string]any{"worker_lease_token": "e2e-lease"})
		case "/api/mineclaw/worker/notify":
			var p notify.WebPushPayload
			_ = json.NewDecoder(r.Body).Decode(&p)
			notifMu.Lock()
			webNotifs = append(webNotifs, p)
			notifMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer tbSrv.Close()

	// Mock stock market server
	stockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		closes := make([]float64, 60)
		for i := range closes {
			closes[i] = 100.0 + float64(i)*1.2 // strong uptrend -> BUY
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"chart": map[string]any{
				"result": []any{
					map[string]any{
						"meta":       map[string]any{"currency": "USD", "regularMarketPrice": 170.8},
						"indicators": map[string]any{"quote": []any{map[string]any{"close": closes}}},
					},
				},
			},
		})
	}))
	defer stockSrv.Close()

	rt, _ := mesh.NewRuntime(mesh.RuntimeConfig{ServerURL: tbSrv.URL, APIKey: "k", WorkerID: "mc-e2e"})
	_ = rt.Register(context.Background())

	cfgMgr, _ := config.NewManager(db, dir, "e2e-key", nil)
	memSt := memory.NewStore(db)
	artSt := artifacts.NewStore(db, dir, nil)
	skillMgr, _ := skills.NewManager(db, cfgMgr, dir)
	repSt := reports.NewStore(db)
	notifier := notify.NewRouter(db, cfgMgr, artSt, notify.NewWebPusher(rt))
	sched := scheduler.NewScheduler(db, repSt, notifier, nil, nil)

	_ = builtins.RegisterFiles(skillMgr, dir)
	_ = builtins.RegisterWebSearch(skillMgr, cfgMgr, builtins.WebSearchOptions{})
	_ = builtins.RegisterPDFTools(skillMgr, artSt)
	_ = builtins.RegisterStockAnalysis(skillMgr, builtins.StockOptions{YahooBaseURL: stockSrv.URL})
	_ = builtins.RegisterNovelWriter(skillMgr, artSt, dir)

	// Scripted LLM client that drives tool calls for each scenario
	scenarioLLM := &fakeLLM{
		fn: func(_ int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			last := req.Messages[len(req.Messages)-1]
			// If vision_analyze calls LLM with multimodal content
			if last.Role == "user" {
				if _, isParts := last.Content.([]llm.ContentPart); isParts {
					return &llm.ChatResponse{
						Model:   "vision-model",
						Choices: []llm.Choice{{Message: llm.Message{Role: "assistant", Content: "Numbers: 05 12 23 34 45 PB:09 Draw: 2026-12-20"}}},
					}, nil
				}
			}
			// If tool result just returned, summarize it
			if last.Role == "tool" {
				return &llm.ChatResponse{
					Model:   "chat-model",
					Choices: []llm.Choice{{Message: llm.Message{Role: "assistant", Content: "Completed tool step: " + last.TextContent()}}},
				}, nil
			}
			txt := last.TextContent()
			switch {
			case txt == "Analyze NVDA stock":
				return &llm.ChatResponse{
					Model: "chat-model",
					Choices: []llm.Choice{{Message: llm.Message{
						Role:      "assistant",
						ToolCalls: []llm.ToolCall{{ID: "s1", Type: "function", Function: llm.ToolCallFunction{Name: "stock_analyze", Arguments: `{"symbol":"NVDA"}`}}},
					}}},
				}, nil
			default:
				return &llm.ChatResponse{
					Model:   "chat-model",
					Choices: []llm.Choice{{Message: llm.Message{Role: "assistant", Content: "# Daily Tech News\n- Go 1.27 released\n- AI agents thriving"}}},
				}, nil
			}
		},
	}
	_ = builtins.RegisterVision(skillMgr, artSt, scenarioLLM, cfgMgr)

	reg := NewRegistry(skillMgr)
	reg.Register(cfgMgr.Tools()...)
	reg.Register(memSt.Tools()...)
	reg.Register(skillMgr.ManagementTools()...)
	reg.Register(repSt.Tools()...)
	reg.Register(notifier.Tools()...)
	reg.Register(sched.Tools(cfgMgr)...)

	eng := NewEngine(Dependencies{
		DB: db, LLM: scenarioLLM, Config: cfgMgr, Memory: memSt, Artifacts: artSt,
		Skills: skillMgr, Reports: repSt, Notifier: notifier, Scheduler: sched, Registry: reg,
	})
	ctx := context.Background()

	// Scenario 1: Daily Tech News Digest via Scheduler -> Report + Web Notification
	newsJob, err := sched.Create(ctx, scheduler.Job{
		UserID: 1, Name: "Daily Tech News", Kind: "once",
		NextRunAt: time.Now().UTC().Add(20 * time.Millisecond).Format(time.RFC3339),
		Payload:   map[string]any{"prompt": "Summarize today's tech news"},
	})
	if err != nil {
		t.Fatalf("Scenario 1 create job: %v", err)
	}
	sched.Start(ctx)
	defer sched.Stop()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		j, _ := sched.GetRaw(ctx, newsJob.ID)
		if j != nil && j.Status == "completed" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	reps, _ := repSt.List(ctx, 1, "", 10)
	if len(reps) < 1 {
		t.Fatalf("Scenario 1 expected report generated")
	}

	// Scenario 2: Stock Investment Analysis via Agent ReAct loop
	stockResp, err := eng.HandleMessage(ctx, ChatRequest{UserID: 1, Message: "Analyze NVDA stock"})
	if err != nil || len(stockResp.ToolTrace) != 1 || stockResp.ToolTrace[0].Name != "stock_analyze" {
		t.Fatalf("Scenario 2 stock analysis failed: resp=%+v err=%v", stockResp, err)
	}

	// Scenario 3: Novel Writing -> Outline, Chapter 1, Export Markdown Artifact
	if _, _, err := skillMgr.ExecuteTool(ctx, 1, "novel_outline", map[string]any{"project": "starlight", "title": "Starlight", "outline": "Ch1: Launch", "chapters_total": float64(3)}); err != nil {
		t.Fatalf("Scenario 3 outline: %v", err)
	}
	if _, _, err := skillMgr.ExecuteTool(ctx, 1, "novel_write_chapter", map[string]any{"project": "starlight", "chapter_number": float64(1), "title": "Launch", "content": "The engines roared."}); err != nil {
		t.Fatalf("Scenario 3 chapter: %v", err)
	}
	expRes, _, err := skillMgr.ExecuteTool(ctx, 1, "novel_compile_markdown", map[string]any{"project": "starlight", "title": "Starlight", "chapters_total": float64(1)})
	if err != nil {
		t.Fatalf("Scenario 3 export: %v", err)
	}
	if expMap, ok := expRes.(map[string]any); !ok || expMap["artifact_id"] == "" {
		t.Fatalf("Scenario 3 expected exported artifact_id, got %+v", expRes)
	}

	// Scenario 4: A3 -> A4 PDF Splitting
	a3Path := filepath.Join(dir, "exam_a3.pdf")
	if err := os.WriteFile(a3Path, makeMinimalA3PDF(), 0o644); err != nil {
		t.Fatal(err)
	}
	a3Art, _ := artSt.RegisterLocal(ctx, 1, "exam_a3.pdf", "application/pdf", a3Path, "user")
	pdfRes, _, err := skillMgr.ExecuteTool(ctx, 1, "pdf_split_a3_to_a4", map[string]any{"artifact_id": a3Art.ID})
	if err != nil {
		t.Fatalf("Scenario 4 pdf split: %v", err)
	}
	pdfMap := pdfRes.(map[string]any)
	outArt, err := artSt.Get(ctx, 1, pdfMap["artifact_id"].(string))
	if err != nil {
		t.Fatalf("Scenario 4 output artifact missing: %v", err)
	}
	dims, err := api.PageDimsFile(outArt.LocalPath)
	if err != nil || len(dims) != 2 {
		t.Fatalf("Scenario 4 expected 2 A4 pages from 1 A3 page, got len=%d err=%v", len(dims), err)
	}

	// Scenario 5: Lottery Ticket Photo Vision + Future One-Shot Check
	pngPath := filepath.Join(dir, "ticket.png")
	_ = os.WriteFile(pngPath, []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, 0o644)
	pngArt, _ := artSt.RegisterLocal(ctx, 1, "ticket.png", "image/png", pngPath, "user")
	visRes, _, err := skillMgr.ExecuteTool(ctx, 1, "image_analyze", map[string]any{"artifact_id": pngArt.ID, "prompt": "Read lottery numbers"})
	if err != nil {
		t.Fatalf("Scenario 5 vision_analyze: %v", err)
	}
	if visMap := visRes.(map[string]any); visMap["analysis"] == "" {
		t.Fatalf("Scenario 5 expected OCR analysis, got %+v", visRes)
	}

	notifMu.Lock()
	defer notifMu.Unlock()
	if len(webNotifs) == 0 {
		t.Fatalf("expected at least 1 web notification delivered to Toolbox")
	}
}

func makeMinimalA3PDF() []byte {
	return []byte("%PDF-1.4\n" +
		"1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n" +
		"2 0 obj << /Type /Pages /Kids [3 0 R] /Count 1 >> endobj\n" +
		"3 0 obj << /Type /Page /Parent 2 0 R /MediaBox [0 0 1190.55 841.89] /Contents 4 0 R /Resources << >> >> endobj\n" +
		"4 0 obj << /Length 0 >> stream\n\nendstream endobj\n" +
		"xref\n0 5\n0000000000 65535 f \n0000000009 00000 n \n0000000058 00000 n \n0000000115 00000 n \n0000000229 00000 n \n" +
		"trailer << /Size 5 /Root 1 0 R >>\nstartxref\n280\n%%EOF\n")
}
