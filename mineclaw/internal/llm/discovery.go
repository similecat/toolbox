package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"mineclaw/internal/mesh"
)

// PeerDescriptor represents a discovered llm-inference or llm-worker peer.
type PeerDescriptor struct {
	WorkerID      string          `json:"worker_id"`
	WorkerName    string          `json:"worker_name"`
	ServiceType   string          `json:"service_type"`
	MachineID     string          `json:"machine_id"`
	HostName      string          `json:"host_name"`
	HealthStatus  string          `json:"health_status"`
	WorkerStatus  string          `json:"worker_status"`
	Endpoints     []mesh.Endpoint `json:"endpoints"`
	Capabilities  map[string]any  `json:"capabilities"`
	BackendAPIKey string          `json:"backend_api_key"`
}

// Models extracts declared model names from capabilities.models.
func (p PeerDescriptor) Models() []ModelInfo {
	var out []ModelInfo
	rawModels, ok := p.Capabilities["models"].([]any)
	if !ok {
		return out
	}
	transportHint := "relay"
	if len(p.Endpoints) > 0 {
		transportHint = "p2p"
	}
	for _, item := range rawModels {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		slug, _ := m["slug"].(string)
		if slug == "" {
			slug = strings.ToLower(name)
		}
		ctxLen := 0
		if f, ok := m["context_length"].(float64); ok {
			ctxLen = int(f)
		}
		lower := strings.ToLower(name)
		isVision := strings.Contains(lower, "vl") || strings.Contains(lower, "vision") || strings.Contains(lower, "gpt-4o") || strings.Contains(lower, "llava") || strings.Contains(lower, "pixtral") || strings.Contains(lower, "gemma-3") || strings.Contains(lower, "qwen2.5-vl") || strings.Contains(lower, "qwen3-vl")
		out = append(out, ModelInfo{
			Name:          name,
			Slug:          slug,
			WorkerID:      p.WorkerID,
			ServiceType:   p.ServiceType,
			TransportHint: transportHint,
			ContextLength: ctxLen,
			Vision:        isVision,
		})
	}
	return out
}

// ServesModel returns true if model is empty or matched by the peer's declared models.
func (p PeerDescriptor) ServesModel(model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return true
	}
	ml := strings.ToLower(model)
	for _, m := range p.Models() {
		if strings.ToLower(m.Name) == ml || strings.ToLower(m.Slug) == ml {
			return true
		}
	}
	// If peer declared no models at all, allow it as a fallback candidate.
	return len(p.Models()) == 0
}

// EffectiveBackendAPIKey returns the direct backend API key for llm-inference peers.
func (p PeerDescriptor) EffectiveBackendAPIKey() string {
	if s := strings.TrimSpace(p.BackendAPIKey); s != "" {
		return s
	}
	if p.Capabilities != nil {
		if s, ok := p.Capabilities["backend_api_key"].(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

type discoveryEntry struct {
	peers     []PeerDescriptor
	etag      string
	fetchedAt time.Time
}

// DiscoveryCache caches /api/services/discover/{llm-inference,llm-worker} responses with ETag support.
type DiscoveryCache struct {
	serverURL  string
	apiKey     string
	httpClient *http.Client
	ttl        time.Duration

	mu      sync.Mutex
	entries map[string]*discoveryEntry
}

// NewDiscoveryCache creates a new discovery cache with default 60s TTL.
func NewDiscoveryCache(serverURL, apiKey string, httpClient *http.Client, ttl time.Duration) *DiscoveryCache {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &DiscoveryCache{
		serverURL:  strings.TrimRight(serverURL, "/"),
		apiKey:     strings.TrimSpace(apiKey),
		httpClient: httpClient,
		ttl:        ttl,
		entries:    make(map[string]*discoveryEntry),
	}
}

// Discover returns healthy routable peers for serviceType, using cached data unless expired or forceRefresh is true.
func (d *DiscoveryCache) Discover(ctx context.Context, serviceType string, forceRefresh bool) ([]PeerDescriptor, error) {
	d.mu.Lock()
	entry := d.entries[serviceType]
	if !forceRefresh && entry != nil && time.Since(entry.fetchedAt) < d.ttl {
		out := append([]PeerDescriptor(nil), entry.peers...)
		d.mu.Unlock()
		return out, nil
	}
	etag := ""
	if entry != nil {
		etag = entry.etag
	}
	d.mu.Unlock()

	url := fmt.Sprintf("%s/api/services/discover/%s", d.serverURL, serviceType)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if d.apiKey != "" {
		req.Header.Set("X-API-Key", d.apiKey)
	}
	if etag != "" && !forceRefresh {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := d.httpClient.Do(req)
	if err != nil {
		if entry != nil {
			return append([]PeerDescriptor(nil), entry.peers...), nil
		}
		return nil, fmt.Errorf("llm discovery %s failed: %w", serviceType, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && entry != nil {
		d.mu.Lock()
		entry.fetchedAt = time.Now()
		out := append([]PeerDescriptor(nil), entry.peers...)
		d.mu.Unlock()
		return out, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("llm discovery %s HTTP %d: %s", serviceType, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed struct {
		Peers []PeerDescriptor `json:"peers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("llm discovery %s decode: %w", serviceType, err)
	}

	healthy := make([]PeerDescriptor, 0, len(parsed.Peers))
	for _, p := range parsed.Peers {
		if p.HealthStatus != "" && p.HealthStatus != "healthy" {
			continue
		}
		if p.WorkerStatus != "" && p.WorkerStatus != "serving" && p.WorkerStatus != "idle" && p.WorkerStatus != "busy" {
			continue
		}
		healthy = append(healthy, p)
	}

	d.mu.Lock()
	d.entries[serviceType] = &discoveryEntry{
		peers:     healthy,
		etag:      resp.Header.Get("ETag"),
		fetchedAt: time.Now(),
	}
	d.mu.Unlock()
	return healthy, nil
}
