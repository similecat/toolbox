package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"mineclaw/internal/config"
	"mineclaw/internal/llm"
	"mineclaw/internal/memory"
	"mineclaw/internal/mesh"
	"mineclaw/internal/reports"
	"mineclaw/internal/scheduler"
	"mineclaw/internal/skills"
	"mineclaw/internal/store"
)

type fakeLLM struct {
	calls int
	fn    func(step int, req llm.ChatRequest) (*llm.ChatResponse, error)
}

func (f *fakeLLM) ChatCompletion(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	f.calls++
	return f.fn(f.calls, req)
}
func (f *fakeLLM) ListModels(_ context.Context) ([]llm.ModelInfo, error) { return nil, nil }
func (f *fakeLLM) Stats() llm.TransportStats                             { return llm.TransportStats{} }

func TestAgentReActLoopToolErrorRecoveryAndSessionIsolation(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "mc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfgMgr, _ := config.NewManager(db, dir, "key", nil)
	memSt := memory.NewStore(db)
	skillMgr, err := skills.NewManager(db, cfgMgr, dir)
	if err != nil {
		t.Fatal(err)
	}
	repSt := reports.NewStore(db)
	sched := scheduler.NewScheduler(db, repSt, nil, nil, nil)

	reg := NewRegistry(skillMgr)
	reg.Register(cfgMgr.Tools()...)
	reg.Register(memSt.Tools()...)
	reg.Register(sched.Tools(cfgMgr)...)

	mock := &fakeLLM{
		fn: func(step int, req llm.ChatRequest) (*llm.ChatResponse, error) {
			switch step {
			case 1:
				return &llm.ChatResponse{
					Model: "test-model",
					Choices: []llm.Choice{{
						Message: llm.Message{
							Role: "assistant",
							ToolCalls: []llm.ToolCall{
								{
									ID:   "tc-1",
									Type: "function",
									Function: llm.ToolCallFunction{
										Name:      "memory_save",
										Arguments: `{"category":"profile","key":"city","content":"Tokyo"}`,
									},
								},
								{
									ID:   "tc-2",
									Type: "function",
									Function: llm.ToolCallFunction{
										Name:      "nonexistent_tool",
										Arguments: `{}`,
									},
								},
							},
						},
					}},
				}, nil
			default:
				sawErr := false
				for _, m := range req.Messages {
					if m.Role == "tool" && strings.Contains(m.TextContent(), "unknown tool") {
						sawErr = true
					}
				}
				if !sawErr {
					t.Errorf("expected tool error message in step 2 context")
				}
				return &llm.ChatResponse{
					Model:   "test-model",
					Choices: []llm.Choice{{Message: llm.Message{Role: "assistant", Content: "Saved your city as Tokyo!"}}},
				}, nil
			}
		},
	}

	eng := NewEngine(Dependencies{
		DB: db, LLM: mock, Config: cfgMgr, Memory: memSt, Skills: skillMgr, Reports: repSt, Scheduler: sched, Registry: reg,
	})

	ctx := context.Background()
	resp, err := eng.HandleMessage(ctx, ChatRequest{UserID: 1, Message: "Remember I live in Tokyo"})
	if err != nil {
		t.Fatalf("HandleMessage failed: %v", err)
	}
	if resp.Reply != "Saved your city as Tokyo!" || len(resp.ToolTrace) != 2 {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Verify memory was actually persisted
	mems, _ := memSt.Search(ctx, 1, "Tokyo", 5)
	if len(mems) != 1 || mems[0].Content != "Tokyo" {
		t.Fatalf("memory not persisted: %+v", mems)
	}

	// Negative: User 2 cannot access User 1's session
	if _, err := eng.HandleMessage(ctx, ChatRequest{UserID: 2, SessionID: resp.SessionID, Message: "Hi"}); err == nil {
		t.Fatal("expected forbidden error when user 2 accesses user 1's session")
	}

	// Verify handlers register cleanly on mesh.Runtime
	rt, err := mesh.NewRuntime(mesh.RuntimeConfig{ServerURL: "http://127.0.0.1:9999", APIKey: "k", WorkerID: "mc-1"})
	if err != nil {
		t.Fatal(err)
	}
	eng.RegisterHandlers(rt)
}
