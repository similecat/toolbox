package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"mineclaw/internal/mesh"
)

func okCompletionJSON(content string) []byte {
	b, _ := json.Marshal(ChatResponse{
		ID:    "cmpl-1",
		Model: "qwen3-32b",
		Choices: []Choice{
			{Index: 0, Message: Message{Role: "assistant", Content: content}, FinishReason: "stop"},
		},
	})
	return b
}

func TestP2PDirectIPv4FirstNoRelay(t *testing.T) {
	var relayCalls atomic.Int32
	var directCalls atomic.Int32

	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer basalt-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(okCompletionJSON("direct-ipv4-ok"))
	}))
	defer directSrv.Close()
	addr := directSrv.Listener.Addr().(*net.TCPAddr)

	toolboxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/services/discover/llm-inference":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"peers": []PeerDescriptor{{
					WorkerID:      "inf-1",
					ServiceType:   "llm-inference",
					MachineID:     "remote-host",
					HealthStatus:  "healthy",
					WorkerStatus:  "serving",
					BackendAPIKey: "basalt-secret",
					Endpoints:     []mesh.Endpoint{{Protocol: "http", Host: "127.0.0.1", Port: addr.Port, Scope: "lan_ipv4"}},
					Capabilities:  map[string]any{"models": []any{map[string]any{"name": "qwen3-32b"}}},
				}},
			})
		case "/api/services/discover/llm-worker":
			_ = json.NewEncoder(w).Encode(map[string]any{"peers": []PeerDescriptor{}})
		default:
			relayCalls.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer toolboxSrv.Close()

	tr := NewTransport(TransportConfig{
		ServerURL:      toolboxSrv.URL,
		APIKey:         "key",
		LocalMachineID: "local-host",
		LocalWorkerID:  "mc-1",
		DialTimeout:    500 * time.Millisecond,
		ReadTimeout:    5 * time.Second,
		PreferP2P:      true,
	})
	client := NewFleetClient(tr)

	resp, err := client.ChatCompletion(context.Background(), ChatRequest{
		Model:    "qwen3-32b",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion failed: %v", err)
	}
	if resp.Choices[0].Message.TextContent() != "direct-ipv4-ok" {
		t.Fatalf("unexpected reply: %q", resp.Choices[0].Message.TextContent())
	}
	if directCalls.Load() != 1 || relayCalls.Load() != 0 {
		t.Fatalf("expected direct=1 relay=0, got direct=%d relay=%d", directCalls.Load(), relayCalls.Load())
	}
	if tr.Stats().P2PIPv4OK != 1 || tr.Stats().P2PDirectOK != 1 {
		t.Fatalf("unexpected stats: %+v", tr.Stats())
	}
}

func TestIPv6FallbackWhenIPv4Unreachable(t *testing.T) {
	ln6, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable in this environment: %v", err)
	}
	srv6 := &httptest.Server{
		Listener: ln6,
		Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(okCompletionJSON("ipv6-ok"))
		})},
	}
	srv6.Start()
	defer srv6.Close()
	port6 := ln6.Addr().(*net.TCPAddr).Port

	// Grab a guaranteed closed IPv4 port.
	closedLn, _ := net.Listen("tcp4", "127.0.0.1:0")
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()

	toolboxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/services/discover/llm-inference":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"peers": []PeerDescriptor{{
					WorkerID:     "inf-v6",
					ServiceType:  "llm-inference",
					MachineID:    "remote-host",
					HealthStatus: "healthy",
					WorkerStatus: "serving",
					Endpoints: []mesh.Endpoint{
						{Protocol: "http", Host: "127.0.0.1", Port: closedPort, Scope: "lan_ipv4"},
						{Protocol: "http", Host: "::1", Port: port6, Scope: "ipv6"},
					},
					Capabilities: map[string]any{"models": []any{map[string]any{"name": "qwen3-32b"}}},
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"peers": []PeerDescriptor{}})
		}
	}))
	defer toolboxSrv.Close()

	tr := NewTransport(TransportConfig{
		ServerURL:      toolboxSrv.URL,
		APIKey:         "key",
		LocalMachineID: "local-host",
		LocalWorkerID:  "mc-1",
		DialTimeout:    500 * time.Millisecond,
		ReadTimeout:    5 * time.Second,
		PreferP2P:      true,
	})
	resp, err := NewFleetClient(tr).ChatCompletion(context.Background(), ChatRequest{
		Model:    "qwen3-32b",
		Messages: []Message{{Role: "user", Content: "ping"}},
	})
	if err != nil {
		t.Fatalf("IPv6 fallback failed: %v", err)
	}
	if resp.Transport != "p2p_ipv6" {
		t.Fatalf("expected p2p_ipv6 transport, got %q", resp.Transport)
	}
	if tr.Stats().P2PIPv6OK != 1 {
		t.Fatalf("expected P2PIPv6OK=1, got %+v", tr.Stats())
	}
}

func TestRelayFallbackWhenAllP2PUnreachable(t *testing.T) {
	closedLn, _ := net.Listen("tcp4", "127.0.0.1:0")
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()

	var relayHits atomic.Int32
	toolboxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/services/discover/llm-inference":
			_ = json.NewEncoder(w).Encode(map[string]any{"peers": []PeerDescriptor{}})
		case "/api/services/discover/llm-worker":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"peers": []PeerDescriptor{{
					WorkerID:     "wrk-nat",
					ServiceType:  "llm-worker",
					MachineID:    "nat-host",
					HealthStatus: "healthy",
					WorkerStatus: "serving",
					Endpoints:    []mesh.Endpoint{{Protocol: "http", Host: "127.0.0.1", Port: closedPort, Scope: "lan_ipv4"}},
					Capabilities: map[string]any{"models": []any{map[string]any{"name": "qwen3-32b"}}},
				}},
			})
		case "/peer/v1/proxy/worker/wrk-nat/proxy_chat":
			relayHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(okCompletionJSON("relay-ok"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer toolboxSrv.Close()

	tr := NewTransport(TransportConfig{
		ServerURL:      toolboxSrv.URL,
		APIKey:         "key",
		LocalMachineID: "local-host",
		LocalWorkerID:  "mc-1",
		DialTimeout:    300 * time.Millisecond,
		ReadTimeout:    5 * time.Second,
		PreferP2P:      true,
	})
	resp, err := NewFleetClient(tr).ChatCompletion(context.Background(), ChatRequest{
		Model:    "qwen3-32b",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("relay fallback failed: %v", err)
	}
	if resp.Transport != "relay" || relayHits.Load() != 1 {
		t.Fatalf("expected relay fallback, got transport=%q hits=%d", resp.Transport, relayHits.Load())
	}
}

func TestBadRequest400NoRetryAndNoRelay(t *testing.T) {
	var relayHits atomic.Int32
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"invalid model"}`, http.StatusBadRequest)
	}))
	defer badSrv.Close()
	port := badSrv.Listener.Addr().(*net.TCPAddr).Port

	toolboxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/services/discover/llm-inference":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"peers": []PeerDescriptor{{
					WorkerID:     "inf-bad",
					ServiceType:  "llm-inference",
					MachineID:    "remote",
					HealthStatus: "healthy",
					WorkerStatus: "serving",
					Endpoints:    []mesh.Endpoint{{Protocol: "http", Host: "127.0.0.1", Port: port, Scope: "lan_ipv4"}},
				}},
			})
		case "/api/services/discover/llm-worker":
			_ = json.NewEncoder(w).Encode(map[string]any{"peers": []PeerDescriptor{}})
		default:
			relayHits.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer toolboxSrv.Close()

	tr := NewTransport(TransportConfig{
		ServerURL:      toolboxSrv.URL,
		APIKey:         "key",
		LocalMachineID: "local",
		PreferP2P:      true,
	})
	_, err := NewFleetClient(tr).ChatCompletion(context.Background(), ChatRequest{
		Model:    "bad-model",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		t.Fatalf("expected APIError 400, got %v", err)
	}
	if relayHits.Load() != 0 {
		t.Fatalf("expected 0 relay hits on 400, got %d", relayHits.Load())
	}
}

func TestNoPeersAndListModelsDedup(t *testing.T) {
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"peers": []PeerDescriptor{}})
	}))
	defer emptySrv.Close()

	trEmpty := NewTransport(TransportConfig{ServerURL: emptySrv.URL, APIKey: "k", PreferP2P: true})
	_, err := NewFleetClient(trEmpty).ChatCompletion(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "hi"}}})
	if !errors.Is(err, ErrNoLLMPeers) {
		t.Fatalf("expected ErrNoLLMPeers, got %v", err)
	}

	// Test ListModels deduplication across llm-inference and llm-worker.
	multiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/services/discover/llm-inference":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"peers": []PeerDescriptor{{
					WorkerID: "inf-1", ServiceType: "llm-inference", HealthStatus: "healthy", WorkerStatus: "serving",
					Endpoints:    []mesh.Endpoint{{Protocol: "http", Host: "10.0.0.2", Port: 8080, Scope: "lan_ipv4"}},
					Capabilities: map[string]any{"models": []any{map[string]any{"name": "Qwen3-32B"}, map[string]any{"name": "Qwen2.5-VL-7B"}}},
				}},
			})
		case "/api/services/discover/llm-worker":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"peers": []PeerDescriptor{{
					WorkerID: "wrk-1", ServiceType: "llm-worker", HealthStatus: "healthy", WorkerStatus: "serving",
					Capabilities: map[string]any{"models": []any{map[string]any{"name": "Qwen3-32B"}, map[string]any{"name": "DeepSeek-R1"}}},
				}},
			})
		}
	}))
	defer multiSrv.Close()

	models, err := NewFleetClient(NewTransport(TransportConfig{ServerURL: multiSrv.URL, APIKey: "k", PreferP2P: true})).ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels failed: %v", err)
	}
	if len(models) != 3 {
		t.Fatalf("expected 3 deduplicated models, got %d: %+v", len(models), models)
	}
}
