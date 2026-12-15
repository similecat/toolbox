package skills

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// SafeWorkspacePath resolves relPath inside <dataDir>/workspace/<userID> and blocks traversal.
func SafeWorkspacePath(dataDir string, userID int64, relPath string) (string, error) {
	base := filepath.Join(dataDir, "workspace", fmt.Sprintf("%d", userID))
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", err
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return "", err
	}
	cleaned := filepath.Clean(relPath)
	if filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("absolute paths are not permitted: %q", relPath)
	}
	target := filepath.Join(absBase, cleaned)
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path traversal blocked: %q escapes user workspace", relPath)
	}
	return absTarget, nil
}

// ValidateArgsPaths checks string arguments that look like file paths for workspace traversal.
func ValidateArgsPaths(dataDir string, userID int64, args map[string]any) error {
	for k, v := range args {
		kl := strings.ToLower(k)
		if kl == "path" || kl == "file" || kl == "filepath" || kl == "filename" || kl == "output_path" || kl == "input_path" {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				if _, err := SafeWorkspacePath(dataDir, userID, s); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// RunExternalSkill executes an external subprocess or HTTP skill with timeout, workspace CWD, and sanitized env.
func RunExternalSkill(
	parentCtx context.Context,
	dataDir string,
	skillDir string,
	m *Manifest,
	toolName string,
	userID int64,
	args map[string]any,
	skillConfig map[string]string,
) (any, error) {
	if err := ValidateArgsPaths(dataDir, userID, args); err != nil {
		return nil, err
	}
	timeout := time.Duration(m.Permissions.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	workspaceDir := filepath.Join(dataDir, "workspace", fmt.Sprintf("%d", userID))
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return nil, err
	}

	reqPayload := map[string]any{
		"tool":      toolName,
		"user_id":   userID,
		"workspace": workspaceDir,
		"args":      args,
		"config":    skillConfig,
	}
	reqBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, err
	}

	if m.Runtime == "http" {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.Entrypoint, bytes.NewReader(reqBytes))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("skill %s http call failed: %w", m.Name, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("skill %s HTTP %d: %s", m.Name, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var out any
		if err := json.Unmarshal(raw, &out); err != nil {
			return map[string]any{"output": string(raw)}, nil
		}
		return out, nil
	}

	entryPath := filepath.Join(skillDir, m.Entrypoint)
	var cmd *exec.Cmd
	switch m.Runtime {
	case "python":
		py := "python3"
		if runtime.GOOS == "windows" {
			py = "python"
		}
		cmd = exec.CommandContext(ctx, py, entryPath)
	case "node":
		cmd = exec.CommandContext(ctx, "node", entryPath)
	case "executable":
		cmd = exec.CommandContext(ctx, entryPath)
	default:
		return nil, fmt.Errorf("unsupported external runtime %q", m.Runtime)
	}

	cmd.Dir = workspaceDir
	cmd.Stdin = bytes.NewReader(reqBytes)

	// Sanitized environment: only PATH, SystemRoot (Windows), TMP/TEMP, and explicitly declared config keys.
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"MINECLAW_WORKSPACE=" + workspaceDir,
		"MINECLAW_SKILL=" + m.Name,
	}
	if sr := os.Getenv("SystemRoot"); sr != "" {
		env = append(env, "SystemRoot="+sr)
	}
	if tmp := os.Getenv("TEMP"); tmp != "" {
		env = append(env, "TEMP="+tmp, "TMP="+tmp)
	}
	for k, v := range skillConfig {
		envKey := "SKILL_CFG_" + strings.ToUpper(strings.ReplaceAll(k, ".", "_"))
		env = append(env, envKey+"="+v)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("skill %s tool %s timed out after %ds", m.Name, toolName, m.Permissions.TimeoutSec)
		}
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("skill %s tool %s failed: %v (stderr: %s)", m.Name, toolName, err, strings.TrimSpace(stderr.String()))
	}

	rawOut := bytes.TrimSpace(stdout.Bytes())
	if len(rawOut) == 0 {
		return map[string]any{"ok": true}, nil
	}
	var parsed any
	if err := json.Unmarshal(rawOut, &parsed); err != nil {
		return map[string]any{"output": string(rawOut)}, nil
	}
	return parsed, nil
}
