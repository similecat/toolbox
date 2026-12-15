package mesh

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// OperationHandler processes a JSON/binary RPC request for a registered operation.
type OperationHandler func(ctx context.Context, body []byte, headers map[string]string) (statusCode int, contentType string, respBody []byte, respHeaders map[string]string)

// RuntimeConfig configures the Toolbox Service Discovery & Relay Runtime.
type RuntimeConfig struct {
	ServerURL            string
	APIKey               string
	VerifySSL            bool
	WorkerID             string
	WorkerName           string
	ServiceType          string
	ServiceVersion       string
	MachineID            string
	HeartbeatIntervalSec int
	MaxConcurrency       int
	RelayWorkers         int
	Capabilities         map[string]any
	Endpoints            []Endpoint
	Logger               *slog.Logger
}

// Runtime manages worker registration, 30s heartbeats, lease tokens, relay polling, and P2P serving.
type Runtime struct {
	cfg        RuntimeConfig
	httpClient *http.Client
	pollClient *http.Client
	logger     *slog.Logger

	mu               sync.RWMutex
	leaseToken       string
	peerAuthToken    string
	peerVerifySecret string
	registered       bool
	workerStatus     string
	statusDetail     string
	handlers         map[string]OperationHandler
	customStats      map[string]any

	totalRequests atomic.Int64
	errorRequests atomic.Int64
	relayRequests atomic.Int64
	p2pRequests   atomic.Int64
	activeTasks   atomic.Int64

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewRuntime creates a new Service Discovery & Relay runtime.
func NewRuntime(cfg RuntimeConfig) (*Runtime, error) {
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.ServerURL == "" || cfg.APIKey == "" {
		return nil, errors.New("mesh: server_url and api_key are required")
	}
	if cfg.ServiceType == "" {
		cfg.ServiceType = "mineclaw"
	}
	if cfg.ServiceVersion == "" {
		cfg.ServiceVersion = "1.0.0"
	}
	if cfg.WorkerName == "" {
		cfg.WorkerName = "Mineclaw Agent"
	}
	if cfg.WorkerID == "" {
		hn, _ := os.Hostname()
		if hn == "" {
			hn = "node"
		}
		cfg.WorkerID = fmt.Sprintf("%s-%s-%d", cfg.ServiceType, sanitizeIDPart(hn), os.Getpid())
	}
	if cfg.HeartbeatIntervalSec < 5 {
		cfg.HeartbeatIntervalSec = 30
	}
	if cfg.MaxConcurrency < 1 {
		cfg.MaxConcurrency = 8
	}
	if cfg.RelayWorkers < 1 {
		cfg.RelayWorkers = 4
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	tlsCfg := &tls.Config{InsecureSkipVerify: !cfg.VerifySSL} //nolint:gosec
	transport := &http.Transport{
		TLSClientConfig:     tlsCfg,
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Runtime{
		cfg: cfg,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
		},
		pollClient: &http.Client{
			Transport: transport,
			Timeout:   45 * time.Second,
		},
		logger:       cfg.Logger,
		workerStatus: "serving",
		handlers:     make(map[string]OperationHandler),
		customStats:  make(map[string]any),
	}, nil
}

// RegisterHandler binds an RPC operation name to its handler.
func (r *Runtime) RegisterHandler(op string, fn OperationHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handlers[op] = fn
}

// RegisterJSONHandler binds a JSON operation handler.
func (r *Runtime) RegisterJSONHandler(op string, fn func(ctx context.Context, payload []byte) (int, any)) {
	r.RegisterHandler(op, func(ctx context.Context, body []byte, _ map[string]string) (int, string, []byte, map[string]string) {
		code, resp := fn(ctx, body)
		if code == 0 {
			code = http.StatusOK
		}
		raw, err := json.Marshal(resp)
		if err != nil {
			errRaw, _ := json.Marshal(map[string]string{"error": err.Error()})
			return http.StatusInternalServerError, "application/json", errRaw, nil
		}
		return code, "application/json", raw, nil
	})
}

// SetCustomStat records a telemetry metric included in heartbeats.
func (r *Runtime) SetCustomStat(key string, val any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.customStats[key] = val
}

// ServerURL returns the Toolbox server base URL.
func (r *Runtime) ServerURL() string { return r.cfg.ServerURL }

// APIKey returns the Toolbox shared API key.
func (r *Runtime) APIKey() string { return r.cfg.APIKey }

// WorkerID returns the worker's registered ID.
func (r *Runtime) WorkerID() string { return r.cfg.WorkerID }

// MachineID returns the worker's machine ID.
func (r *Runtime) MachineID() string { return r.cfg.MachineID }

// HTTPClient returns the configured HTTP client (with TLS settings).
func (r *Runtime) HTTPClient() *http.Client { return r.httpClient }

// AuthHeaders returns the headers required by Toolbox worker-gated endpoints.
func (r *Runtime) AuthHeaders() map[string]string {
	r.mu.RLock()
	lease := r.leaseToken
	peerTok := r.peerAuthToken
	r.mu.RUnlock()
	h := map[string]string{
		"X-API-Key":      r.cfg.APIKey,
		"X-Worker-Id":    r.cfg.WorkerID,
		"X-Service-Type": r.cfg.ServiceType,
	}
	if lease != "" {
		h["X-Worker-Lease"] = lease
	}
	if peerTok != "" {
		h["X-Peer-Token"] = peerTok
	}
	return h
}

// PeerAuthToken returns the current signed peer token.
func (r *Runtime) PeerAuthToken() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.peerAuthToken
}

// PeerVerifySecret returns the HMAC secret for offline peer token verification.
func (r *Runtime) PeerVerifySecret() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.peerVerifySecret
}

// Register calls POST /api/services/register and stores the returned lease & peer tokens.
func (r *Runtime) Register(ctx context.Context) error {
	hn, _ := os.Hostname()
	caps := make(map[string]any, len(r.cfg.Capabilities)+2)
	for k, v := range r.cfg.Capabilities {
		caps[k] = v
	}
	if _, ok := caps["transport"]; !ok {
		transports := []string{"relay"}
		if len(r.cfg.Endpoints) > 0 {
			transports = []string{"p2p", "relay"}
		}
		caps["transport"] = transports
	}
	if ops := r.RegisteredOperations(); len(ops) > 0 {
		caps["operations"] = ops
	}
	payload := map[string]any{
		"worker_id":          r.cfg.WorkerID,
		"worker_name":        r.cfg.WorkerName,
		"service_type":       r.cfg.ServiceType,
		"service_version":    r.cfg.ServiceVersion,
		"machine_id":         r.cfg.MachineID,
		"host_name":          hn,
		"os_info":            OSSummary(),
		"endpoints":          r.cfg.Endpoints,
		"capabilities":       caps,
		"worker_status":      "serving",
		"max_concurrency":    r.cfg.MaxConcurrency,
		"heartbeat_interval": r.cfg.HeartbeatIntervalSec,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.ServerURL+"/api/services/register", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", r.cfg.APIKey)

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("mesh: register request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("mesh: register HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed struct {
		WorkerLeaseToken string `json:"worker_lease_token"`
		PeerAuthToken    string `json:"peer_auth_token"`
		PeerVerifySecret string `json:"peer_verify_secret"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("mesh: decode register response: %w", err)
	}
	r.mu.Lock()
	r.leaseToken = parsed.WorkerLeaseToken
	r.peerAuthToken = parsed.PeerAuthToken
	r.peerVerifySecret = parsed.PeerVerifySecret
	r.registered = true
	r.mu.Unlock()
	r.logger.Info("mesh worker registered", "worker_id", r.cfg.WorkerID, "service_type", r.cfg.ServiceType)
	return nil
}

// Heartbeat sends a single heartbeat; returns reRegister=true if server responds 205 Reset Content.
func (r *Runtime) Heartbeat(ctx context.Context) (bool, error) {
	r.mu.RLock()
	stats := make(map[string]any, len(r.customStats)+4)
	for k, v := range r.customStats {
		stats[k] = v
	}
	stats["total_requests"] = r.totalRequests.Load()
	stats["failed_requests"] = r.errorRequests.Load()
	stats["relay_requests"] = r.relayRequests.Load()
	stats["p2p_requests"] = r.p2pRequests.Load()
	status := r.workerStatus
	detail := r.statusDetail
	r.mu.RUnlock()

	payload := map[string]any{
		"worker_id":     r.cfg.WorkerID,
		"worker_status": status,
		"status_detail": detail,
		"active_tasks":  r.activeTasks.Load(),
		"queue_depth":   0,
		"stats":         stats,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.ServerURL+"/api/services/heartbeat", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range r.AuthHeaders() {
		req.Header.Set(k, v)
	}

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("mesh: heartbeat request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode == http.StatusResetContent || resp.StatusCode == http.StatusPreconditionRequired {
		return true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("mesh: heartbeat HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		PeerAuthToken    string `json:"peer_auth_token"`
		PeerVerifySecret string `json:"peer_verify_secret"`
	}
	if json.Unmarshal(raw, &parsed) == nil {
		r.mu.Lock()
		if parsed.PeerAuthToken != "" {
			r.peerAuthToken = parsed.PeerAuthToken
		}
		if parsed.PeerVerifySecret != "" {
			r.peerVerifySecret = parsed.PeerVerifySecret
		}
		r.mu.Unlock()
	}
	return false, nil
}

// Deregister informs Toolbox that this worker is shutting down.
func (r *Runtime) Deregister(ctx context.Context) error {
	payload := map[string]any{"worker_id": r.cfg.WorkerID}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.ServerURL+"/api/services/deregister", bytes.NewReader(body))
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
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// Start registers the worker and launches background heartbeat + relay polling goroutines.
func (r *Runtime) Start(parentCtx context.Context) error {
	if err := r.Register(parentCtx); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parentCtx)
	r.cancel = cancel

	r.wg.Add(1)
	go r.heartbeatLoop(ctx)

	r.wg.Add(1)
	go r.relayPollLoop(ctx)
	return nil
}

// Stop cancels background loops, waits briefly, and sends deregister.
func (r *Runtime) Stop(ctx context.Context) {
	if r.cancel != nil {
		r.cancel()
	}
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
	}
	deregCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = r.Deregister(deregCtx)
}

func (r *Runtime) heartbeatLoop(ctx context.Context) {
	defer r.wg.Done()
	interval := time.Duration(r.cfg.HeartbeatIntervalSec) * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reReg, err := r.Heartbeat(ctx)
			if err != nil {
				r.logger.Warn("mesh heartbeat failed", "err", err)
				continue
			}
			if reReg {
				r.logger.Info("mesh server requested re-registration (205)")
				if err := r.Register(ctx); err != nil {
					r.logger.Warn("mesh re-registration failed", "err", err)
				}
			}
		}
	}
}

func (r *Runtime) dispatch(ctx context.Context, op string, body []byte, headers map[string]string, isP2P bool) (int, string, []byte, map[string]string) {
	r.totalRequests.Add(1)
	if isP2P {
		r.p2pRequests.Add(1)
	} else {
		r.relayRequests.Add(1)
	}
	r.activeTasks.Add(1)
	defer r.activeTasks.Add(-1)

	r.mu.RLock()
	fn, ok := r.handlers[op]
	r.mu.RUnlock()
	if !ok {
		r.errorRequests.Add(1)
		raw, _ := json.Marshal(map[string]string{"error": fmt.Sprintf("unknown operation %q", op)})
		return http.StatusNotFound, "application/json", raw, nil
	}

	defer func() {
		if rec := recover(); rec != nil {
			r.errorRequests.Add(1)
			r.logger.Error("mesh handler panic", "op", op, "panic", rec)
		}
	}()

	code, ct, respBody, respHeaders := fn(ctx, body, headers)
	if code >= 500 {
		r.errorRequests.Add(1)
	}
	if ct == "" {
		ct = "application/json"
	}
	return code, ct, respBody, respHeaders
}

// RegisteredOperations returns the sorted list of registered operation names.
func (r *Runtime) RegisteredOperations() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ops := make([]string, 0, len(r.handlers))
	for k := range r.handlers {
		ops = append(ops, k)
	}
	return ops
}
