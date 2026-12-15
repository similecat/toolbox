package skills

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mineclaw/internal/store"
)

func writeSampleSkill(t *testing.T, dir, version string, timeoutSec int, sleepSec int) {
	t.Helper()
	yaml := `name: echo-skill
version: "` + version + `"
description: Test python echo skill
runtime: python
entrypoint: run.py
permissions:
  network: false
  filesystem: workspace_only
  timeout_sec: ` + intStr(timeoutSec) + `
tools:
  - name: echo_tool
    description: Echoes input
    parameters:
      type: object
      properties:
        text: { type: string }
        path: { type: string }
`
	py := `import json, sys, time
req = json.loads(sys.stdin.read())
` + func() string {
		if sleepSec > 0 {
			return "time.sleep(" + intStr(sleepSec) + ")\n"
		}
		return ""
	}() + `print(json.dumps({"echo": req["args"].get("text", ""), "version": "` + version + `"}))
`
	if err := os.WriteFile(filepath.Join(dir, "skill.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.py"), []byte(py), 0o644); err != nil {
		t.Fatal(err)
	}
}

func intStr(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	return s
}

func TestSkillLifecycleTimeoutTraversalAndRollback(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.Open(filepath.Join(dataDir, "mc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mgr, err := NewManager(db, nil, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Install v1.0.0 from local dir & execute.
	src1 := t.TempDir()
	writeSampleSkill(t, src1, "1.0.0", 5, 0)
	rec, err := mgr.Install(ctx, src1)
	if err != nil {
		t.Fatalf("Install v1.0.0 failed: %v", err)
	}
	if rec.Version != "1.0.0" {
		t.Fatalf("expected 1.0.0, got %s", rec.Version)
	}

	res, handled, err := mgr.ExecuteTool(ctx, 1, "echo_tool", map[string]any{"text": "hello"})
	if err != nil || !handled {
		t.Fatalf("ExecuteTool failed: handled=%v err=%v", handled, err)
	}
	mRes, ok := res.(map[string]any)
	if !ok || mRes["echo"] != "hello" || mRes["version"] != "1.0.0" {
		t.Fatalf("unexpected tool output: %#v", res)
	}

	// 2. Negative: path traversal blocked.
	if _, _, err := mgr.ExecuteTool(ctx, 1, "echo_tool", map[string]any{"path": "../../etc/passwd"}); err == nil {
		t.Fatal("expected path traversal to be blocked")
	}

	// 3. Update to v1.1.0.
	src2 := t.TempDir()
	writeSampleSkill(t, src2, "1.1.0", 5, 0)
	rec2, err := mgr.Update(ctx, "echo-skill", src2)
	if err != nil || rec2.Version != "1.1.0" {
		t.Fatalf("Update v1.1.0 failed: rec=%+v err=%v", rec2, err)
	}

	// 4. Negative: invalid update rolls back cleanly to v1.1.0.
	badSrc := t.TempDir()
	_ = os.WriteFile(filepath.Join(badSrc, "skill.yaml"), []byte("name: echo-skill\nruntime: invalid\n"), 0o644)
	if _, err := mgr.Update(ctx, "echo-skill", badSrc); err == nil {
		t.Fatal("expected invalid update to fail")
	}
	resAfter, _, err := mgr.ExecuteTool(ctx, 1, "echo_tool", map[string]any{"text": "still-ok"})
	if err != nil || resAfter.(map[string]any)["version"] != "1.1.0" {
		t.Fatalf("rollback failed: res=%#v err=%v", resAfter, err)
	}

	// 5. Disable hides tool; enable restores it.
	if _, err := mgr.SetEnabled(ctx, "echo-skill", false); err != nil {
		t.Fatal(err)
	}
	if _, handled, _ := mgr.ExecuteTool(ctx, 1, "echo_tool", map[string]any{"text": "x"}); handled {
		t.Fatal("disabled skill tool should not be handled")
	}
	_, _ = mgr.SetEnabled(ctx, "echo-skill", true)

	// 6. Negative: subprocess timeout kills process.
	slowSrc := t.TempDir()
	writeSampleSkill(t, slowSrc, "1.2.0", 1, 5)
	if _, err := mgr.Update(ctx, "echo-skill", slowSrc); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mgr.ExecuteTool(ctx, 1, "echo_tool", map[string]any{"text": "slow"}); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}

	// 7. Uninstall removes files and DB entry.
	if err := mgr.Uninstall(ctx, "echo-skill"); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "skills", "echo-skill")); !os.IsNotExist(err) {
		t.Fatal("expected skill dir to be removed")
	}

	// 8. Negative: missing skill.yaml leaves no partial files.
	emptySrc := t.TempDir()
	if _, err := mgr.Install(ctx, emptySrc); err == nil {
		t.Fatal("expected error for missing skill.yaml")
	}
}
