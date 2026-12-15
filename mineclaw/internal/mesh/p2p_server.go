package mesh

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// P2PServer serves optional direct peer RPC endpoints:
//   - GET  /peer/v1/health
//   - GET  /peer/v1/manifest
//   - POST /peer/v1/invoke/<op>
type P2PServer struct {
	runtime *Runtime
	server  *http.Server
	addr    string
}

// NewP2PServer creates a direct P2P HTTP server backed by the given Runtime.
func NewP2PServer(rt *Runtime, host string, port int) *P2PServer {
	if host == "" {
		host = "0.0.0.0"
	}
	p := &P2PServer{
		runtime: rt,
		addr:    net.JoinHostPort(host, fmt.Sprintf("%d", port)),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/peer/v1/health", p.handleHealth)
	mux.HandleFunc("/peer/v1/manifest", p.handleManifest)
	mux.HandleFunc("/peer/v1/invoke/", p.handleInvoke)

	p.server = &http.Server{
		Addr:              p.addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return p
}

// Handler returns the underlying http.Handler (useful for httptest).
func (p *P2PServer) Handler() http.Handler {
	return p.server.Handler
}

// Start binds and begins serving asynchronously, returning the actual listening address.
func (p *P2PServer) Start() (string, error) {
	ln, err := net.Listen("tcp", p.addr)
	if err != nil {
		return "", err
	}
	p.addr = ln.Addr().String()
	go func() {
		if err := p.server.Serve(ln); err != nil && err != http.ErrServerClosed {
			p.runtime.logger.Warn("p2p server stopped", "err", err)
		}
	}()
	return p.addr, nil
}

// Shutdown gracefully stops the P2P HTTP server.
func (p *P2PServer) Shutdown(ctx context.Context) error {
	return p.server.Shutdown(ctx)
}

func (p *P2PServer) authorize(r *http.Request) bool {
	// 1. Offline X-Peer-Token HMAC verification
	if tok := strings.TrimSpace(r.Header.Get("X-Peer-Token")); tok != "" {
		if _, ok := VerifyPeerAuthToken(tok, p.runtime.PeerVerifySecret(), time.Now()); ok {
			return true
		}
	}
	// 2. Shared API key fallback
	if key := strings.TrimSpace(r.Header.Get("X-API-Key")); key != "" {
		expected := p.runtime.APIKey()
		if expected != "" && subtle.ConstantTimeCompare([]byte(key), []byte(expected)) == 1 {
			return true
		}
	}
	return false
}

func (p *P2PServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":       "ok",
		"worker_id":    p.runtime.WorkerID(),
		"service_type": p.runtime.cfg.ServiceType,
	})
}

func (p *P2PServer) handleManifest(w http.ResponseWriter, r *http.Request) {
	if !p.authorize(r) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"worker_id":    p.runtime.WorkerID(),
		"service_type": p.runtime.cfg.ServiceType,
		"operations":   p.runtime.RegisteredOperations(),
	})
}

func (p *P2PServer) handleInvoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	if !p.authorize(r) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}
	op := strings.TrimPrefix(r.URL.Path, "/peer/v1/invoke/")
	op = strings.Trim(op, "/")
	if op == "" || strings.Contains(op, "/") {
		http.Error(w, `{"error":"invalid operation"}`, http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		http.Error(w, `{"error":"failed to read body"}`, http.StatusBadRequest)
		return
	}
	headers := make(map[string]string, len(r.Header))
	for k, vals := range r.Header {
		if len(vals) > 0 {
			headers[k] = vals[0]
		}
	}
	code, ct, respBody, respHeaders := p.runtime.dispatch(r.Context(), op, body, headers, true)
	for k, v := range respHeaders {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(code)
	_, _ = w.Write(respBody)
}
