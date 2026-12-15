package llm

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mineclaw/internal/mesh"
)

const (
	defaultDialTimeout      = 2 * time.Second
	defaultReadTimeout      = 300 * time.Second
	circuitBreakerCooldown  = 30 * time.Second
)

// TransportConfig configures the P2P-first + Relay-fallback LLM transport.
type TransportConfig struct {
	ServerURL      string
	APIKey         string
	VerifySSL      bool
	LocalMachineID string
	LocalWorkerID  string
	PeerTokenFunc  func() string
	DialTimeout    time.Duration
	ReadTimeout    time.Duration
	PreferP2P      bool
}

// Transport routes OpenAI chat completions P2P-first (IPv4/IPv6/Direct/Worker) and falls back to Toolbox Relay.
type Transport struct {
	cfg       TransportConfig
	discovery *DiscoveryCache
	tlsCfg    *tls.Config

	clientV4  *http.Client
	clientV6  *http.Client
	clientAny *http.Client

	mu           sync.Mutex
	breakerUntil map[string]time.Time // endpoint key -> cooldown expiry
	winnerCache  map[string]string    // worker_id -> winning endpoint BaseURL

	p2pIPv4OK   atomic.Int64
	p2pIPv6OK   atomic.Int64
	p2pDirectOK atomic.Int64
	relayOK     atomic.Int64
	totalErrors atomic.Int64
	lastRoute   atomic.Value // string
}

// NewTransport constructs a P2P-first + Relay-fallback transport.
func NewTransport(cfg TransportConfig) *Transport {
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultDialTimeout
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = defaultReadTimeout
	}

	tlsCfg := &tls.Config{InsecureSkipVerify: !cfg.VerifySSL} //nolint:gosec
	makeClient := func(network string) *http.Client {
		dialer := &net.Dialer{
			Timeout:   cfg.DialTimeout,
			KeepAlive: 30 * time.Second,
		}
		tr := &http.Transport{
			TLSClientConfig:     tlsCfg,
			MaxIdleConns:        32,
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     60 * time.Second,
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				if network == "" {
					return dialer.DialContext(ctx, "tcp", addr)
				}
				return dialer.DialContext(ctx, network, addr)
			},
		}
		return &http.Client{
			Transport: tr,
			Timeout:   cfg.ReadTimeout,
		}
	}

	discClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: tlsCfg},
		Timeout:   10 * time.Second,
	}

	t := &Transport{
		cfg:          cfg,
		discovery:    NewDiscoveryCache(cfg.ServerURL, cfg.APIKey, discClient, 60*time.Second),
		tlsCfg:       tlsCfg,
		clientV4:     makeClient("tcp4"),
		clientV6:     makeClient("tcp6"),
		clientAny:    makeClient(""),
		breakerUntil: make(map[string]time.Time),
		winnerCache:  make(map[string]string),
	}
	t.lastRoute.Store("none")
	return t
}

// Discovery returns the underlying discovery cache.
func (t *Transport) Discovery() *DiscoveryCache {
	return t.discovery
}

// Stats returns a snapshot of transport telemetry.
func (t *Transport) Stats() TransportStats {
	lr, _ := t.lastRoute.Load().(string)
	return TransportStats{
		P2PIPv4OK:   t.p2pIPv4OK.Load(),
		P2PIPv6OK:   t.p2pIPv6OK.Load(),
		P2PDirectOK: t.p2pDirectOK.Load(),
		RelayOK:     t.relayOK.Load(),
		TotalErrors: t.totalErrors.Load(),
		LastRoute:   lr,
	}
}

func (t *Transport) isCircuitOpen(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	until, ok := t.breakerUntil[key]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(t.breakerUntil, key)
		return false
	}
	return true
}

func (t *Transport) tripCircuit(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.breakerUntil[key] = time.Now().Add(circuitBreakerCooldown)
}

func (t *Transport) recordWinner(workerID, baseURL string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.winnerCache[workerID] = baseURL
}

func (t *Transport) getWinner(workerID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.winnerCache[workerID]
}

// RankEndpoints orders endpoints according to locality (same machine_id vs remote) and winner cache.
func RankEndpoints(localMachineID, peerMachineID, winningBaseURL string, eps []mesh.Endpoint) []mesh.Endpoint {
	sameMachine := localMachineID != "" && peerMachineID != "" && localMachineID == peerMachineID
	scopeRank := func(scope string) int {
		switch scope {
		case "loopback":
			if sameMachine {
				return 1
			}
			return 999 // never try loopback for remote machines
		case "lan_ipv4":
			return 2
		case "ipv6":
			return 3
		case "hostname":
			return 4
		case "public":
			return 5
		default:
			return 6
		}
	}

	filtered := make([]mesh.Endpoint, 0, len(eps))
	for _, ep := range eps {
		if ep.Host == "" || ep.Port <= 0 {
			continue
		}
		if !sameMachine && ep.Scope == "loopback" {
			continue
		}
		filtered = append(filtered, ep)
	}

	sort.SliceStable(filtered, func(i, j int) bool {
		bi := filtered[i].BaseURL()
		bj := filtered[j].BaseURL()
		if winningBaseURL != "" {
			if bi == winningBaseURL && bj != winningBaseURL {
				return true
			}
			if bj == winningBaseURL && bi != winningBaseURL {
				return false
			}
		}
		return scopeRank(filtered[i].Scope) < scopeRank(filtered[j].Scope)
	})
	return filtered
}

func (t *Transport) clientForScope(scope string) *http.Client {
	switch scope {
	case "lan_ipv4", "public", "loopback":
		return t.clientV4
	case "ipv6":
		return t.clientV6
	default:
		return t.clientAny
	}
}

// DoChat executes an OpenAI chat completion request using P2P-first then Relay fallback.
func (t *Transport) DoChat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	req.Stream = false
	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	infPeers, _ := t.discovery.Discover(ctx, "llm-inference", false)
	wrkPeers, _ := t.discovery.Discover(ctx, "llm-worker", false)

	// Filter peers matching requested model.
	matchInf := filterByModel(infPeers, req.Model)
	matchWrk := filterByModel(wrkPeers, req.Model)

	if len(matchInf) == 0 && len(matchWrk) == 0 {
		// Force refresh once before giving up.
		infPeers, _ = t.discovery.Discover(ctx, "llm-inference", true)
		wrkPeers, _ = t.discovery.Discover(ctx, "llm-worker", true)
		matchInf = filterByModel(infPeers, req.Model)
		matchWrk = filterByModel(wrkPeers, req.Model)
		if len(matchInf) == 0 && len(matchWrk) == 0 {
			t.totalErrors.Add(1)
			return nil, ErrNoLLMPeers
		}
	}

	var lastErr error

	// Phase 1: Direct P2P calls (if PreferP2P is true).
	localHost, _ := os.Hostname()
	if t.cfg.PreferP2P {
		// 1a. Try llm-inference direct OpenAI endpoints.
		for _, peer := range matchInf {
			localID := t.cfg.LocalMachineID
			peerID := peer.MachineID
			if (localID == "" || peerID == "") && localHost != "" && strings.EqualFold(localHost, peer.HostName) {
				localID = "host:" + strings.ToLower(localHost)
				peerID = localID
			}
			ranked := RankEndpoints(localID, peerID, t.getWinner(peer.WorkerID), peer.Endpoints)
			for _, ep := range ranked {
				if ctx.Err() != nil {
					t.totalErrors.Add(1)
					return nil, ctx.Err()
				}
				url := ep.BaseURL() + "/v1/chat/completions"
				if t.isCircuitOpen(url) {
					continue
				}
				headers := map[string]string{
					"Content-Type": "application/json",
					"Accept":       "application/json",
				}
				if key := peer.EffectiveBackendAPIKey(); key != "" {
					headers["Authorization"] = "Bearer " + key
				}
				resp, err := t.sendOnce(ctx, t.clientForScope(ep.Scope), url, bodyBytes, headers)
				if err == nil {
					t.recordWinner(peer.WorkerID, ep.BaseURL())
					t.recordRouteSuccess(ep.Scope, true)
					resp.Transport = "p2p_" + ep.Scope
					resp.PeerID = peer.WorkerID
					return resp, nil
				}
				if ctx.Err() != nil {
					t.totalErrors.Add(1)
					return nil, ctx.Err()
				}
				var apiErr *APIError
				if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != 408 && apiErr.StatusCode != 429 {
					t.totalErrors.Add(1)
					return nil, apiErr
				}
				t.tripCircuit(url)
				lastErr = err
			}
		}

		// 1b. Try llm-worker P2P RPC endpoints.
		for _, peer := range matchWrk {
			localID := t.cfg.LocalMachineID
			peerID := peer.MachineID
			if (localID == "" || peerID == "") && localHost != "" && strings.EqualFold(localHost, peer.HostName) {
				localID = "host:" + strings.ToLower(localHost)
				peerID = localID
			}
			ranked := RankEndpoints(localID, peerID, t.getWinner(peer.WorkerID), peer.Endpoints)
			for _, ep := range ranked {
				if ctx.Err() != nil {
					t.totalErrors.Add(1)
					return nil, ctx.Err()
				}
				url := ep.BaseURL() + "/peer/v1/invoke/proxy_chat"
				if t.isCircuitOpen(url) {
					continue
				}
				headers := map[string]string{
					"Content-Type":       "application/json",
					"Accept":             "application/json",
					"X-API-Key":          t.cfg.APIKey,
					"X-Caller-Worker-Id": t.cfg.LocalWorkerID,
				}
				if t.cfg.PeerTokenFunc != nil {
					if tok := t.cfg.PeerTokenFunc(); tok != "" {
						headers["X-Peer-Token"] = tok
					}
				}
				resp, err := t.sendOnce(ctx, t.clientForScope(ep.Scope), url, bodyBytes, headers)
				if err == nil {
					t.recordWinner(peer.WorkerID, ep.BaseURL())
					t.recordRouteSuccess(ep.Scope, false)
					resp.Transport = "p2p_" + ep.Scope
					resp.PeerID = peer.WorkerID
					return resp, nil
				}
				if ctx.Err() != nil {
					t.totalErrors.Add(1)
					return nil, ctx.Err()
				}
				var apiErr *APIError
				if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != 408 && apiErr.StatusCode != 429 {
					t.totalErrors.Add(1)
					return nil, apiErr
				}
				t.tripCircuit(url)
				lastErr = err
			}
		}
	}

	if ctx.Err() != nil {
		t.totalErrors.Add(1)
		return nil, ctx.Err()
	}

	// Phase 2: Toolbox Relay Router fallback.
	relayTargets := make([]string, 0, len(matchWrk)+1)
	for _, peer := range matchWrk {
		relayTargets = append(relayTargets, fmt.Sprintf("%s/peer/v1/proxy/worker/%s/proxy_chat?timeout=%d", t.cfg.ServerURL, peer.WorkerID, int(t.cfg.ReadTimeout.Seconds())))
	}
	if len(relayTargets) == 0 {
		relayTargets = append(relayTargets, fmt.Sprintf("%s/peer/v1/proxy/service/llm-worker/proxy_chat?timeout=%d", t.cfg.ServerURL, int(t.cfg.ReadTimeout.Seconds())))
	}

	relayHeaders := map[string]string{
		"Content-Type":   "application/json",
		"Accept":         "application/json",
		"X-API-Key":      t.cfg.APIKey,
		"X-Worker-Id":    t.cfg.LocalWorkerID,
		"X-Service-Type": "mineclaw",
	}
	for _, url := range relayTargets {
		resp, err := t.sendOnce(ctx, t.clientAny, url, bodyBytes, relayHeaders)
		if err == nil {
			t.relayOK.Add(1)
			t.lastRoute.Store("relay")
			resp.Transport = "relay"
			return resp, nil
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != 408 && apiErr.StatusCode != 429 {
			t.totalErrors.Add(1)
			return nil, apiErr
		}
		lastErr = err
	}

	t.totalErrors.Add(1)
	if lastErr != nil {
		return nil, fmt.Errorf("all LLM endpoints and relay fallback failed: %w", lastErr)
	}
	return nil, ErrNoLLMPeers
}

func (t *Transport) sendOnce(ctx context.Context, client *http.Client, url string, body []byte, headers map[string]string) (*ChatResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("read response from %s: %w", url, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return nil, &APIError{StatusCode: resp.StatusCode, Message: msg}
	}

	var parsed ChatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode non-JSON response from %s: %w", url, err)
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("empty choices in response from %s", url)
	}
	return &parsed, nil
}

func (t *Transport) recordRouteSuccess(scope string, direct bool) {
	if direct {
		t.p2pDirectOK.Add(1)
	}
	switch scope {
	case "ipv6":
		t.p2pIPv6OK.Add(1)
	case "lan_ipv4", "loopback", "public":
		t.p2pIPv4OK.Add(1)
	}
	t.lastRoute.Store("p2p_" + scope)
}

func filterByModel(peers []PeerDescriptor, model string) []PeerDescriptor {
	if strings.TrimSpace(model) == "" {
		return peers
	}
	var out []PeerDescriptor
	for _, p := range peers {
		if p.ServesModel(model) {
			out = append(out, p)
		}
	}
	return out
}
