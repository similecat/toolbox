package mesh

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type relayPollRequest struct {
	RequestID string            `json:"request_id"`
	WorkerID  string            `json:"worker_id"`
	Operation string            `json:"operation"`
	TimeoutMS int               `json:"timeout_ms"`
	Headers   map[string]string `json:"headers"`
	BodyB64   string            `json:"body_b64"`
}

type relayPollResponse struct {
	Requests []relayPollRequest `json:"requests"`
}

type relayResultItem struct {
	RequestID   string            `json:"request_id"`
	StatusCode  int               `json:"status_code"`
	ContentType string            `json:"content_type"`
	Headers     map[string]string `json:"headers,omitempty"`
	BodyB64     string            `json:"body_b64"`
}

func (r *Runtime) relayPollLoop(ctx context.Context) {
	defer r.wg.Done()
	sem := make(chan struct{}, r.cfg.RelayWorkers)
	var inflight sync.WaitGroup
	defer inflight.Wait()

	backoff := 500 * time.Millisecond
	const maxBackoff = 15 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}
		reqs, reReg, err := r.pollOnce(ctx, 25)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.logger.Warn("relay poll failed", "err", err, "backoff", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
			continue
		}
		backoff = 500 * time.Millisecond

		if reReg {
			r.logger.Info("relay poll received admission error, re-registering")
			if err := r.Register(ctx); err != nil {
				r.logger.Warn("relay re-register failed", "err", err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Second):
				}
			}
			continue
		}

		for _, item := range reqs {
			reqItem := item
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			inflight.Add(1)
			go func() {
				defer inflight.Done()
				defer func() { <-sem }()
				r.handleRelayItem(ctx, reqItem)
			}()
		}
	}
}

func (r *Runtime) pollOnce(ctx context.Context, waitSec int) ([]relayPollRequest, bool, error) {
	url := fmt.Sprintf("%s/api/services/relay/poll?wait_sec=%d", r.cfg.ServerURL, waitSec)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, err
	}
	for k, v := range r.AuthHeaders() {
		req.Header.Set(k, v)
	}
	resp, err := r.pollClient.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))

	if resp.StatusCode == http.StatusPreconditionRequired || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusResetContent {
		return nil, true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, fmt.Errorf("relay poll HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed relayPollResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, false, fmt.Errorf("relay poll decode: %w", err)
	}
	return parsed.Requests, false, nil
}

func (r *Runtime) handleRelayItem(parentCtx context.Context, item relayPollRequest) {
	timeout := 120 * time.Second
	if item.TimeoutMS > 0 {
		timeout = time.Duration(item.TimeoutMS) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	var body []byte
	if item.BodyB64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(item.BodyB64)
		if err != nil {
			errRaw, _ := json.Marshal(map[string]string{"error": "invalid base64 request body"})
			_ = r.postRelayResult(parentCtx, relayResultItem{
				RequestID:   item.RequestID,
				StatusCode:  http.StatusBadRequest,
				ContentType: "application/json",
				BodyB64:     base64.StdEncoding.EncodeToString(errRaw),
			})
			return
		}
		body = decoded
	}

	code, ct, respBody, respHeaders := r.dispatch(ctx, item.Operation, body, item.Headers, false)
	if err := r.postRelayResult(parentCtx, relayResultItem{
		RequestID:   item.RequestID,
		StatusCode:  code,
		ContentType: ct,
		Headers:     respHeaders,
		BodyB64:     base64.StdEncoding.EncodeToString(respBody),
	}); err != nil {
		r.logger.Warn("post relay result failed", "request_id", item.RequestID, "err", err)
	}
}

func (r *Runtime) postRelayResult(ctx context.Context, res relayResultItem) error {
	payload := map[string]any{"results": []relayResultItem{res}}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	postCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(postCtx, http.MethodPost, r.cfg.ServerURL+"/api/services/relay/result", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range r.AuthHeaders() {
		req.Header.Set(k, v)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("relay result HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	return nil
}
