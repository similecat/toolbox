package mesh

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMeshRegisterHeartbeatRelayAndP2P(t *testing.T) {
	const apiKey = "test-api-key"
	const peerSecret = "test-peer-secret"

	var registerCount atomic.Int32
	var deregisterCount atomic.Int32
	var heartbeatCount atomic.Int32
	var forceReset atomic.Bool

	var mu sync.Mutex
	var queued []relayPollRequest
	results := make(chan relayResultItem, 8)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/services/register":
			registerCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":                 true,
				"worker_lease_token": "lease-123",
				"peer_auth_token":    SignPeerAuthToken("mc-test", "mineclaw", peerSecret, time.Now().Add(10*time.Minute).Unix()),
				"peer_verify_secret": peerSecret,
			})
		case "/api/services/heartbeat":
			heartbeatCount.Add(1)
			if forceReset.Swap(false) {
				w.WriteHeader(http.StatusResetContent)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/api/services/deregister":
			deregisterCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/api/services/relay/poll":
			mu.Lock()
			batch := queued
			queued = nil
			mu.Unlock()
			if len(batch) == 0 {
				time.Sleep(20 * time.Millisecond)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(relayPollResponse{Requests: batch})
		case "/api/services/relay/result":
			var body struct {
				Results []relayResultItem `json:"results"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, res := range body.Results {
				results <- res
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "accepted": len(body.Results)})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt, err := NewRuntime(RuntimeConfig{
		ServerURL:            srv.URL,
		APIKey:               apiKey,
		WorkerID:             "mc-test",
		HeartbeatIntervalSec: 5,
		RelayWorkers:         2,
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	rt.RegisterJSONHandler("status", func(ctx context.Context, payload []byte) (int, any) {
		return http.StatusOK, map[string]any{"ok": true, "worker": "mc-test"}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if registerCount.Load() != 1 {
		t.Fatalf("expected 1 registration, got %d", registerCount.Load())
	}

	// Test 205 Reset Content triggers re-register.
	forceReset.Store(true)
	reReg, err := rt.Heartbeat(ctx)
	if err != nil || !reReg {
		t.Fatalf("expected reReg=true on 205, got reReg=%v err=%v", reReg, err)
	}
	if err := rt.Register(ctx); err != nil {
		t.Fatalf("re-register failed: %v", err)
	}

	// Enqueue valid relay RPC ("status") and unknown relay RPC ("nonexistent").
	mu.Lock()
	queued = append(queued,
		relayPollRequest{
			RequestID: "req-1",
			WorkerID:  "mc-test",
			Operation: "status",
			TimeoutMS: 5000,
			BodyB64:   base64.StdEncoding.EncodeToString([]byte(`{}`)),
		},
		relayPollRequest{
			RequestID: "req-2",
			WorkerID:  "mc-test",
			Operation: "unknown_op",
			TimeoutMS: 5000,
			BodyB64:   base64.StdEncoding.EncodeToString([]byte(`{}`)),
		},
	)
	mu.Unlock()

	got := map[string]relayResultItem{}
	for i := 0; i < 2; i++ {
		select {
		case res := <-results:
			got[res.RequestID] = res
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for relay result %d", i)
		}
	}
	if got["req-1"].StatusCode != http.StatusOK {
		t.Fatalf("req-1 expected 200, got %d", got["req-1"].StatusCode)
	}
	if got["req-2"].StatusCode != http.StatusNotFound {
		t.Fatalf("req-2 expected 404, got %d", got["req-2"].StatusCode)
	}

	// Test P2P Server authorization (valid X-Peer-Token vs expired/tampered token).
	p2p := NewP2PServer(rt, "127.0.0.1", 0)
	p2pSrv := httptest.NewServer(p2p.Handler())
	defer p2pSrv.Close()

	validTok := SignPeerAuthToken("caller-1", "chat", peerSecret, time.Now().Add(5*time.Minute).Unix())
	req, _ := http.NewRequest(http.MethodPost, p2pSrv.URL+"/peer/v1/invoke/status", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("X-Peer-Token", validTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("P2P invoke failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected P2P 200, got %d", resp.StatusCode)
	}

	// Expired token + bad API key -> 401.
	expiredTok := SignPeerAuthToken("caller-1", "chat", peerSecret, time.Now().Add(-5*time.Minute).Unix())
	req2, _ := http.NewRequest(http.MethodPost, p2pSrv.URL+"/peer/v1/invoke/status", bytes.NewReader([]byte(`{}`)))
	req2.Header.Set("X-Peer-Token", expiredTok)
	req2.Header.Set("X-API-Key", "wrong-key")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("P2P invoke 2 failed: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected P2P 401, got %d", resp2.StatusCode)
	}

	// Stop must deregister cleanly within 3s.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer stopCancel()
	rt.Stop(stopCtx)
	if deregisterCount.Load() != 1 {
		t.Fatalf("expected 1 deregister call, got %d", deregisterCount.Load())
	}
}
