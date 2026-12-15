package config

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"mineclaw/internal/store"
)

const MaskedSecret = "****"

// Manager manages layered global + per-user configuration with AES-256-GCM secret encryption.
type Manager struct {
	db       *store.DB
	defaults map[string]string
	encKey   []byte // 32 bytes for AES-256-GCM
}

// Entry represents a single config key/value returned to callers.
type Entry struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Scope    string `json:"scope"` // "default", "global", "user"
	IsSecret bool   `json:"is_secret"`
}

// NewManager initializes the config manager, deriving or persisting a 32-byte AES-256 key.
func NewManager(db *store.DB, dataDir, passphrase string, defaults map[string]string) (*Manager, error) {
	key, err := resolveEncryptionKey(dataDir, passphrase)
	if err != nil {
		return nil, err
	}
	merged := map[string]string{
		"llm.default_model":       "",
		"llm.vision_model":        "",
		"llm.timeout_sec":         "300",
		"llm.prefer_p2p":          "true",
		"user.timezone":           "UTC",
		"user.email":              "",
		"notify.default_channels": `["web"]`,
		"notify.quiet_hours":      "",
		"smtp.host":               "",
		"smtp.port":               "587",
		"smtp.username":           "",
		"smtp.password":           "",
		"smtp.from":               "",
		"search.provider":         "duckduckgo",
		"search.api_key":          "",
		"search.searxng_url":      "",
	}
	for k, v := range defaults {
		merged[k] = v
	}
	return &Manager{db: db, defaults: merged, encKey: key}, nil
}

func resolveEncryptionKey(dataDir, passphrase string) ([]byte, error) {
	if s := strings.TrimSpace(passphrase); s != "" {
		sum := sha256.Sum256([]byte(s))
		return sum[:], nil
	}
	keyPath := filepath.Join(dataDir, "secret.key")
	if b, err := os.ReadFile(keyPath); err == nil && len(b) >= 32 {
		sum := sha256.Sum256(b)
		return sum[:], nil
	}
	raw := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return nil, fmt.Errorf("config: generate key: %w", err)
	}
	if dataDir != "" {
		_ = os.MkdirAll(dataDir, 0o755)
		_ = os.WriteFile(keyPath, []byte(base64.StdEncoding.EncodeToString(raw)), 0o600)
	}
	sum := sha256.Sum256([]byte(base64.StdEncoding.EncodeToString(raw)))
	return sum[:], nil
}

// IsSecretKey returns true if key must be encrypted at rest and masked on read.
func IsSecretKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "smtp.password" || k == "search.api_key" {
		return true
	}
	return strings.HasSuffix(k, ".password") ||
		strings.HasSuffix(k, ".secret") ||
		strings.HasSuffix(k, ".api_key") ||
		strings.HasSuffix(k, ".token")
}

// ValidateValue enforces typed schemas for known keys.
func ValidateValue(key, value string) error {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 128 {
		return errors.New("config key must be 1-128 characters")
	}
	val := strings.TrimSpace(value)
	switch key {
	case "user.timezone":
		if val == "" {
			return nil
		}
		if _, err := time.LoadLocation(val); err != nil {
			return fmt.Errorf("invalid IANA timezone %q: %w", val, err)
		}
	case "user.email", "smtp.from":
		if val == "" {
			return nil
		}
		addr, err := mail.ParseAddress(val)
		if err != nil || !strings.Contains(addr.Address, "@") || !strings.Contains(strings.Split(addr.Address, "@")[1], ".") {
			return fmt.Errorf("invalid email address %q", val)
		}
	case "smtp.port":
		if val == "" {
			return nil
		}
		p, err := strconv.Atoi(val)
		if err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("smtp.port must be an integer between 1 and 65535")
		}
	case "llm.timeout_sec":
		if val == "" {
			return nil
		}
		n, err := strconv.Atoi(val)
		if err != nil || n < 5 || n > 1800 {
			return fmt.Errorf("llm.timeout_sec must be between 5 and 1800")
		}
	case "llm.prefer_p2p":
		if val != "true" && val != "false" {
			return fmt.Errorf("llm.prefer_p2p must be 'true' or 'false'")
		}
	case "notify.default_channels":
		if val == "" {
			return nil
		}
		var chans []string
		if err := json.Unmarshal([]byte(val), &chans); err != nil {
			// Also allow comma-separated form like "web,email"
			parts := strings.Split(val, ",")
			for _, p := range parts {
				p = strings.TrimSpace(strings.ToLower(p))
				if p != "" {
					chans = append(chans, p)
				}
			}
		}
		for _, ch := range chans {
			if ch != "web" && ch != "email" {
				return fmt.Errorf("unsupported notification channel %q (allowed: web, email)", ch)
			}
		}
	case "search.provider":
		switch strings.ToLower(val) {
		case "", "duckduckgo", "searxng", "tavily", "brave":
		default:
			return fmt.Errorf("unsupported search.provider %q", val)
		}
	}
	return nil
}

func userScope(userID int64) string {
	return fmt.Sprintf("user:%d", userID)
}

func (m *Manager) encrypt(plaintext string) (string, error) {
	block, err := aes.NewCipher(m.encKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return "enc:v1:" + base64.StdEncoding.EncodeToString(ct), nil
}

func (m *Manager) decrypt(stored string) (string, error) {
	if !strings.HasPrefix(stored, "enc:v1:") {
		return stored, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, "enc:v1:"))
	if err != nil {
		return "", fmt.Errorf("config: invalid ciphertext encoding: %w", err)
	}
	block, err := aes.NewCipher(m.encKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("config: ciphertext too short")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", fmt.Errorf("config: decrypt failed (key mismatch or corrupt ciphertext): %w", err)
	}
	return string(pt), nil
}

// Set stores a config key for userID (or global if isGlobal=true and caller is admin).
func (m *Manager) Set(ctx context.Context, userID int64, key, value string, isGlobal, isAdmin bool) error {
	if isGlobal && !isAdmin {
		return errors.New("forbidden: only admins can modify global config")
	}
	if err := ValidateValue(key, value); err != nil {
		return err
	}
	scope := userScope(userID)
	if isGlobal {
		scope = "global"
	}
	secret := IsSecretKey(key)
	storedVal := value
	if secret && value != "" {
		enc, err := m.encrypt(value)
		if err != nil {
			return err
		}
		storedVal = enc
	}
	secInt := 0
	if secret {
		secInt = 1
	}
	_, err := m.db.Exec(ctx,
		`INSERT INTO configs(scope, key, value, is_secret, updated_at) VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(scope, key) DO UPDATE SET value=excluded.value, is_secret=excluded.is_secret, updated_at=excluded.updated_at`,
		scope, key, storedVal, secInt, store.NowRFC3339())
	return err
}

// Reset removes a user override (or global override if admin).
func (m *Manager) Reset(ctx context.Context, userID int64, key string, isGlobal, isAdmin bool) error {
	if isGlobal && !isAdmin {
		return errors.New("forbidden: only admins can reset global config")
	}
	scope := userScope(userID)
	if isGlobal {
		scope = "global"
	}
	_, err := m.db.Exec(ctx, `DELETE FROM configs WHERE scope = ? AND key = ?`, scope, key)
	return err
}

// GetInternal retrieves the decrypted effective value for internal subsystems (SMTP, Search, LLM).
func (m *Manager) GetInternal(ctx context.Context, userID int64, key string) (string, error) {
	// 1. User override
	if val, isSec, found, err := m.fetchRaw(ctx, userScope(userID), key); err != nil {
		return "", err
	} else if found {
		if isSec {
			return m.decrypt(val)
		}
		return val, nil
	}
	// 2. Global override
	if val, isSec, found, err := m.fetchRaw(ctx, "global", key); err != nil {
		return "", err
	} else if found {
		if isSec {
			return m.decrypt(val)
		}
		return val, nil
	}
	// 3. Bootstrap defaults
	return m.defaults[key], nil
}

// GetMasked returns the effective config entry with secrets masked as "****".
func (m *Manager) GetMasked(ctx context.Context, userID int64, key string) (Entry, error) {
	if val, isSec, found, err := m.fetchRaw(ctx, userScope(userID), key); err != nil {
		return Entry{}, err
	} else if found {
		return m.formatMasked(key, val, "user", isSec || IsSecretKey(key)), nil
	}
	if val, isSec, found, err := m.fetchRaw(ctx, "global", key); err != nil {
		return Entry{}, err
	} else if found {
		return m.formatMasked(key, val, "global", isSec || IsSecretKey(key)), nil
	}
	val := m.defaults[key]
	return m.formatMasked(key, val, "default", IsSecretKey(key)), nil
}

// ListMasked returns all effective config entries for userID, with all secrets masked.
func (m *Manager) ListMasked(ctx context.Context, userID int64) ([]Entry, error) {
	byKey := make(map[string]Entry, len(m.defaults))
	for k, v := range m.defaults {
		byKey[k] = m.formatMasked(k, v, "default", IsSecretKey(k))
	}

	applyScope := func(scope, label string) error {
		rows, err := m.db.SQL().QueryContext(ctx, `SELECT key, value, is_secret FROM configs WHERE scope = ?`, scope)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k, v string
			var sec int
			if err := rows.Scan(&k, &v, &sec); err != nil {
				return err
			}
			byKey[k] = m.formatMasked(k, v, label, sec == 1 || IsSecretKey(k))
		}
		return rows.Err()
	}

	if err := applyScope("global", "global"); err != nil {
		return nil, err
	}
	if err := applyScope(userScope(userID), "user"); err != nil {
		return nil, err
	}

	out := make([]Entry, 0, len(byKey))
	for _, e := range byKey {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (m *Manager) formatMasked(key, val, scope string, isSec bool) Entry {
	display := val
	if isSec && val != "" {
		display = MaskedSecret
	}
	return Entry{Key: key, Value: display, Scope: scope, IsSecret: isSec}
}

func (m *Manager) fetchRaw(ctx context.Context, scope, key string) (string, bool, bool, error) {
	var val string
	var sec int
	err := m.db.SQL().QueryRowContext(ctx, `SELECT value, is_secret FROM configs WHERE scope = ? AND key = ?`, scope, key).Scan(&val, &sec)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	return val, sec == 1, true, nil
}
