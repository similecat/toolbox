package notify

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mineclaw/internal/artifacts"
	"mineclaw/internal/config"
	"mineclaw/internal/mesh"
	"mineclaw/internal/store"
)

// startMockSMTP starts a lightweight plain SMTP server capturing the raw DATA payload.
func startMockSMTP(t *testing.T) (host string, port int, captured func() string, cleanup func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var dataBuf strings.Builder
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				rw := bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c))
				_, _ = rw.WriteString("220 mock-smtp ready\r\n")
				_ = rw.Flush()
				inData := false
				for {
					line, err := rw.ReadString('\n')
					if err != nil {
						return
					}
					if inData {
						if strings.TrimRight(line, "\r\n") == "." {
							inData = false
							_, _ = rw.WriteString("250 OK\r\n")
							_ = rw.Flush()
							continue
						}
						mu.Lock()
						dataBuf.WriteString(line)
						mu.Unlock()
						continue
					}
					upper := strings.ToUpper(strings.TrimSpace(line))
					switch {
					case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
						_, _ = rw.WriteString("250-mock-smtp\r\n250 OK\r\n")
					case strings.HasPrefix(upper, "MAIL FROM"), strings.HasPrefix(upper, "RCPT TO"):
						_, _ = rw.WriteString("250 OK\r\n")
					case upper == "DATA":
						inData = true
						_, _ = rw.WriteString("354 End data with <CR><LF>.<CR><LF>\r\n")
					case upper == "QUIT":
						_, _ = rw.WriteString("221 Bye\r\n")
						_ = rw.Flush()
						return
					default:
						_, _ = rw.WriteString("250 OK\r\n")
					}
					_ = rw.Flush()
				}
			}(conn)
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port, func() string {
		mu.Lock()
		defer mu.Unlock()
		return dataBuf.String()
	}, func() { _ = ln.Close() }
}

func TestNotifyWebEmailQuietHoursIsolationAndInjection(t *testing.T) {
	dataDir := t.TempDir()
	db, _ := store.Open(filepath.Join(dataDir, "mc.db"))
	defer db.Close()
	cfgMgr, _ := config.NewManager(db, dataDir, "key", nil)
	artStore := artifacts.NewStore(db, dataDir, nil)

	var webReceived []WebPushPayload
	toolboxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/services/register":
			_ = json.NewEncoder(w).Encode(map[string]any{"worker_lease_token": "lease-1"})
		case "/api/mineclaw/worker/notify":
			var p WebPushPayload
			_ = json.NewDecoder(r.Body).Decode(&p)
			webReceived = append(webReceived, p)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer toolboxSrv.Close()

	rt, _ := mesh.NewRuntime(mesh.RuntimeConfig{ServerURL: toolboxSrv.URL, APIKey: "k", WorkerID: "mc-1"})
	_ = rt.Register(context.Background())

	smtpHost, smtpPort, capturedSMTP, closeSMTP := startMockSMTP(t)
	defer closeSMTP()

	ctx := context.Background()
	_ = cfgMgr.Set(ctx, 1, "user.email", "alice@example.com", false, false)
	_ = cfgMgr.Set(ctx, 1, "smtp.host", smtpHost, false, false)
	_ = cfgMgr.Set(ctx, 1, "smtp.port", stringFromInt(smtpPort), false, false)
	_ = cfgMgr.Set(ctx, 1, "smtp.from", "bot@example.com", false, false)

	pdfPath := filepath.Join(dataDir, "sample.pdf")
	_ = os.WriteFile(pdfPath, []byte("%PDF-1.4 sample"), 0o644)
	art, _ := artStore.RegisterLocal(ctx, 1, "sample.pdf", "application/pdf", pdfPath, "mineclaw")

	router := NewRouter(db, cfgMgr, artStore, NewWebPusher(rt))
	router.retryBackoff = []time.Duration{10 * time.Millisecond}

	// 1. Web + Email with HTML + PDF attachment
	res := router.Notify(ctx, Request{
		UserID:      1,
		Title:       "Daily Digest",
		Body:        "Plain text summary",
		HTMLBody:    "<h1>Daily Digest</h1>",
		ArtifactIDs: []string{art.ID},
		Channels:    []string{"web", "email"},
	})
	if len(res) != 2 || res[0].Status != "sent" || res[1].Status != "sent" {
		t.Fatalf("expected both web & email sent, got %+v", res)
	}
	if len(webReceived) != 1 || !strings.Contains(capturedSMTP(), "Daily Digest") || !strings.Contains(capturedSMTP(), "sample.pdf") {
		t.Fatalf("missing web push or SMTP HTML/attachment payload")
	}

	// 2. Quiet hours defers non-urgent, allows urgent immediately
	_ = cfgMgr.Set(ctx, 1, "notify.quiet_hours", "22:00-07:00", false, false)
	router.nowFunc = func() time.Time { return time.Date(2026, 12, 15, 23, 30, 0, 0, time.UTC) }
	qRes := router.Notify(ctx, Request{UserID: 1, Title: "Routine", Body: "zzz", Channels: []string{"web"}, Urgent: false})
	if qRes[0].Status != "deferred" {
		t.Fatalf("expected deferred during quiet hours, got %+v", qRes)
	}
	uRes := router.Notify(ctx, Request{UserID: 1, Title: "NVDA BUY Signal!", Body: "Flipped", Channels: []string{"web"}, Urgent: true})
	if uRes[0].Status != "sent" {
		t.Fatalf("expected urgent to bypass quiet hours, got %+v", uRes)
	}
	_ = cfgMgr.Reset(ctx, 1, "notify.quiet_hours", false, false)

	// 3. Channel isolation: unreachable SMTP fails email, still succeeds on web
	_ = cfgMgr.Set(ctx, 1, "smtp.host", "127.0.0.1", false, false)
	_ = cfgMgr.Set(ctx, 1, "smtp.port", "1", false, false) // closed port
	isoRes := router.Notify(ctx, Request{UserID: 1, Title: "Alert", Body: "Test", Channels: []string{"email", "web"}})
	if isoRes[0].Status != "failed" || isoRes[1].Status != "sent" {
		t.Fatalf("channel isolation broken: %+v", isoRes)
	}

	// 4. Header injection rejected
	if _, err := BuildMIMEMessage("bot@example.com", EmailMessage{To: "alice@example.com", Subject: "Hi\r\nBcc: evil@attacker.com"}); err == nil {
		t.Fatal("expected header injection to be rejected")
	}

	// 5. Missing SMTP / email returns clear actionable error
	if err := SendSMTP(SMTPConfig{}, EmailMessage{To: "", Subject: "Test"}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("expected clear unconfigured SMTP error, got %v", err)
	}
}

func stringFromInt(n int) string {
	b := []byte{}
	if n == 0 {
		return "0"
	}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
