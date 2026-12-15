package notify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"mineclaw/internal/artifacts"
	"mineclaw/internal/config"
	"mineclaw/internal/llm"
	"mineclaw/internal/store"
)

// Request describes a multi-channel notification dispatch request.
type Request struct {
	UserID      int64
	UserEmail   string
	SessionID   string
	Title       string
	Body        string
	HTMLBody    string
	ReportID    string
	ArtifactIDs []string
	Channels    []string // "web", "email"
	Urgent      bool
	DedupKey    string
}

// ChannelResult records the delivery outcome for one channel.
type ChannelResult struct {
	Channel string `json:"channel"`
	Status  string `json:"status"` // sent, deferred, deduplicated, failed
	Error   string `json:"error,omitempty"`
}

// Router dispatches notifications across web & email channels with quiet hours, deduplication, and retries.
type Router struct {
	db           *store.DB
	cfgMgr       *config.Manager
	artStore     *artifacts.Store
	webPusher    *WebPusher
	emailSender  func(SMTPConfig, EmailMessage) error
	retryBackoff []time.Duration
	nowFunc      func() time.Time
}

// NewRouter creates a Notification Router.
func NewRouter(db *store.DB, cfgMgr *config.Manager, artStore *artifacts.Store, webPusher *WebPusher) *Router {
	return &Router{
		db:           db,
		cfgMgr:       cfgMgr,
		artStore:     artStore,
		webPusher:    webPusher,
		emailSender:  SendSMTP,
		retryBackoff: []time.Duration{200 * time.Millisecond, 500 * time.Millisecond},
		nowFunc:      time.Now,
	}
}

func newNotifID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "ntf_" + hex.EncodeToString(b)
}

// Notify delivers a notification to all requested channels with channel isolation.
func (r *Router) Notify(ctx context.Context, req Request) []ChannelResult {
	channels := req.Channels
	if len(channels) == 0 && r.cfgMgr != nil {
		if raw, err := r.cfgMgr.GetInternal(ctx, req.UserID, "notify.default_channels"); err == nil && raw != "" {
			_ = json.Unmarshal([]byte(raw), &channels)
		}
	}
	if len(channels) == 0 {
		channels = []string{"web"}
	}

	// Deduplication check (suppress identical dedup_key within 10 minutes).
	if req.DedupKey != "" && r.isDuplicate(ctx, req.DedupKey, 10*time.Minute) {
		res := make([]ChannelResult, 0, len(channels))
		for _, ch := range channels {
			res = append(res, ChannelResult{Channel: ch, Status: "deduplicated"})
		}
		return res
	}

	// Quiet hours check (bypassed when Urgent=true).
	if !req.Urgent && r.inQuietHours(ctx, req.UserID) {
		res := make([]ChannelResult, 0, len(channels))
		for _, ch := range channels {
			r.logDelivery(ctx, req.UserID, ch, req.DedupKey, req.Title, "deferred", 0, "quiet hours active")
			res = append(res, ChannelResult{Channel: ch, Status: "deferred"})
		}
		return res
	}

	results := make([]ChannelResult, 0, len(channels))
	for _, ch := range channels {
		ch = strings.ToLower(strings.TrimSpace(ch))
		var err error
		attempts := 0
		for attempt := 0; attempt <= len(r.retryBackoff); attempt++ {
			attempts = attempt + 1
			switch ch {
			case "web":
				err = r.sendWeb(ctx, req)
			case "email":
				err = r.sendEmail(ctx, req)
			default:
				err = fmt.Errorf("unsupported channel %q", ch)
			}
			if err == nil {
				break
			}
			// Don't retry configuration/validation errors.
			msg := err.Error()
			if strings.Contains(msg, "not configured") || strings.Contains(msg, "injection rejected") || strings.Contains(msg, "unsupported channel") {
				break
			}
			if attempt < len(r.retryBackoff) {
				select {
				case <-ctx.Done():
					err = ctx.Err()
					break
				case <-time.After(r.retryBackoff[attempt]):
				}
			}
		}

		if err != nil {
			r.logDelivery(ctx, req.UserID, ch, req.DedupKey, req.Title, "failed", attempts, err.Error())
			results = append(results, ChannelResult{Channel: ch, Status: "failed", Error: err.Error()})
		} else {
			r.logDelivery(ctx, req.UserID, ch, req.DedupKey, req.Title, "sent", attempts, "")
			results = append(results, ChannelResult{Channel: ch, Status: "sent"})
		}
	}
	return results
}

func (r *Router) sendWeb(ctx context.Context, req Request) error {
	if r.webPusher == nil {
		return fmt.Errorf("web notification pusher not configured")
	}
	return r.webPusher.Send(ctx, WebPushPayload{
		UserID:      req.UserID,
		SessionID:   req.SessionID,
		Title:       req.Title,
		Body:        req.Body,
		ReportID:    req.ReportID,
		ArtifactIDs: req.ArtifactIDs,
		Urgent:      req.Urgent,
	})
}

func (r *Router) sendEmail(ctx context.Context, req Request) error {
	var smtpCfg SMTPConfig
	toEmail := strings.TrimSpace(req.UserEmail)
	if r.cfgMgr != nil {
		if cfgEmail, err := r.cfgMgr.GetInternal(ctx, req.UserID, "user.email"); err == nil && strings.TrimSpace(cfgEmail) != "" {
			toEmail = strings.TrimSpace(cfgEmail)
		}
		smtpCfg.Host, _ = r.cfgMgr.GetInternal(ctx, req.UserID, "smtp.host")
		if pStr, _ := r.cfgMgr.GetInternal(ctx, req.UserID, "smtp.port"); pStr != "" {
			smtpCfg.Port, _ = strconv.Atoi(pStr)
		}
		smtpCfg.Username, _ = r.cfgMgr.GetInternal(ctx, req.UserID, "smtp.username")
		smtpCfg.Password, _ = r.cfgMgr.GetInternal(ctx, req.UserID, "smtp.password")
		smtpCfg.From, _ = r.cfgMgr.GetInternal(ctx, req.UserID, "smtp.from")
	}

	var atts []EmailAttachment
	if r.artStore != nil {
		for _, aid := range req.ArtifactIDs {
			if art, err := r.artStore.Get(ctx, req.UserID, aid); err == nil && art.LocalPath != "" {
				atts = append(atts, EmailAttachment{
					Filename: art.Filename,
					MimeType: art.MimeType,
					Path:     art.LocalPath,
				})
			}
		}
	}

	return r.emailSender(smtpCfg, EmailMessage{
		To:          toEmail,
		Subject:     req.Title,
		TextBody:    req.Body,
		HTMLBody:    req.HTMLBody,
		Attachments: atts,
	})
}

func (r *Router) isDuplicate(ctx context.Context, dedupKey string, window time.Duration) bool {
	var createdAt string
	err := r.db.SQL().QueryRowContext(ctx,
		`SELECT created_at FROM notification_logs WHERE dedup_key = ? AND status = 'sent' ORDER BY created_at DESC LIMIT 1`,
		dedupKey).Scan(&createdAt)
	if err != nil {
		return false
	}
	t, err := time.Parse(time.RFC3339, createdAt)
	if err != nil {
		return false
	}
	return r.nowFunc().UTC().Sub(t) < window
}

// inQuietHours checks HH:MM-HH:MM configured in notify.quiet_hours using user.timezone.
func (r *Router) inQuietHours(ctx context.Context, userID int64) bool {
	if r.cfgMgr == nil {
		return false
	}
	qh, _ := r.cfgMgr.GetInternal(ctx, userID, "notify.quiet_hours")
	qh = strings.TrimSpace(qh)
	if qh == "" {
		return false
	}
	parts := strings.Split(qh, "-")
	if len(parts) != 2 {
		return false
	}
	startMin, ok1 := parseHHMM(parts[0])
	endMin, ok2 := parseHHMM(parts[1])
	if !ok1 || !ok2 {
		return false
	}
	tzName, _ := r.cfgMgr.GetInternal(ctx, userID, "user.timezone")
	loc := time.UTC
	if tzName != "" {
		if l, err := time.LoadLocation(tzName); err == nil {
			loc = l
		}
	}
	now := r.nowFunc().In(loc)
	curMin := now.Hour()*60 + now.Minute()
	if startMin <= endMin {
		return curMin >= startMin && curMin < endMin
	}
	// Wraps midnight (e.g. 22:00-07:00)
	return curMin >= startMin || curMin < endMin
}

func parseHHMM(s string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

func (r *Router) logDelivery(ctx context.Context, userID int64, channel, dedupKey, title, status string, attempts int, lastErr string) {
	now := store.NowRFC3339()
	_, _ = r.db.Exec(ctx,
		`INSERT INTO notification_logs(id, user_id, channel, dedup_key, title, status, attempts, last_error, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		newNotifID(), userID, channel, dedupKey, title, status, attempts, lastErr, now, now)
}

// Tools exposes notify_send to the agent.
func (r *Router) Tools() []config.ToolSpec {
	return []config.ToolSpec{
		{
			Definition: llm.Tool{
				Type: "function",
				Function: llm.ToolFunction{
					Name:        "notify_send",
					Description: "Send a notification to the user via Web inbox and/or Email.",
					Parameters: map[string]any{
						"type": "object",
						"properties": map[string]any{
							"title":        map[string]any{"type": "string"},
							"body":         map[string]any{"type": "string"},
							"channels":     map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"web", "email"}}},
							"report_id":    map[string]any{"type": "string"},
							"artifact_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"urgent":       map[string]any{"type": "boolean"},
						},
						"required": []string{"title", "body"},
					},
				},
			},
			Execute: func(ctx context.Context, userID int64, _ bool, args map[string]any) (any, error) {
				title, _ := args["title"].(string)
				body, _ := args["body"].(string)
				reportID, _ := args["report_id"].(string)
				urgent, _ := args["urgent"].(bool)
				var chans []string
				if rawC, ok := args["channels"].([]any); ok {
					for _, c := range rawC {
						if cs, ok := c.(string); ok {
							chans = append(chans, cs)
						}
					}
				}
				var aids []string
				if rawA, ok := args["artifact_ids"].([]any); ok {
					for _, a := range rawA {
						if as, ok := a.(string); ok {
							aids = append(aids, as)
						}
					}
				}
				res := r.Notify(ctx, Request{
					UserID:      userID,
					Title:       title,
					Body:        body,
					ReportID:    reportID,
					ArtifactIDs: aids,
					Channels:    chans,
					Urgent:      urgent,
				})
				return map[string]any{"results": res}, nil
			},
		},
	}
}
