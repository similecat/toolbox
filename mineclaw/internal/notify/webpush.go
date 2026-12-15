package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"mineclaw/internal/mesh"
)

// WebPushPayload is posted to Toolbox POST /api/mineclaw/worker/notify.
type WebPushPayload struct {
	UserID      int64    `json:"user_id"`
	SessionID   string   `json:"session_id,omitempty"`
	Title       string   `json:"title"`
	Body        string   `json:"body"`
	ReportID    string   `json:"report_id,omitempty"`
	ArtifactIDs []string `json:"artifact_ids,omitempty"`
	Urgent      bool     `json:"urgent,omitempty"`
}

// WebPusher delivers notifications to Toolbox's web notification inbox.
type WebPusher struct {
	runtime *mesh.Runtime
	client  *http.Client
}

// NewWebPusher constructs a WebPusher.
func NewWebPusher(rt *mesh.Runtime) *WebPusher {
	c := &http.Client{Timeout: 15 * time.Second}
	if rt != nil && rt.HTTPClient() != nil {
		c = &http.Client{Transport: rt.HTTPClient().Transport, Timeout: 15 * time.Second}
	}
	return &WebPusher{runtime: rt, client: c}
}

// Send posts a notification to POST /api/mineclaw/worker/notify.
func (w *WebPusher) Send(ctx context.Context, p WebPushPayload) error {
	if w.runtime == nil {
		return errors.New("webpush: mesh runtime not configured")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	url := w.runtime.ServerURL() + "/api/mineclaw/worker/notify"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range w.runtime.AuthHeaders() {
		req.Header.Set(k, v)
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return fmt.Errorf("webpush request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("webpush HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	return nil
}
