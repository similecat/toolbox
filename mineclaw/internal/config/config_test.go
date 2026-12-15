package config

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"mineclaw/internal/store"
)

func TestConfigLayeredEncryptionAndValidation(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "mc.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	mgr, err := NewManager(db, dir, "master-passphrase", map[string]string{
		"llm.default_model": "Qwen3-32B",
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	ctx := context.Background()

	// 1. User override persists and overrides default.
	if err := mgr.Set(ctx, 1, "user.timezone", "Asia/Shanghai", false, false); err != nil {
		t.Fatalf("Set timezone: %v", err)
	}
	tz, err := mgr.GetInternal(ctx, 1, "user.timezone")
	if err != nil || tz != "Asia/Shanghai" {
		t.Fatalf("expected Asia/Shanghai, got %q err=%v", tz, err)
	}
	// User 2 still gets default UTC.
	tz2, _ := mgr.GetInternal(ctx, 2, "user.timezone")
	if tz2 != "UTC" {
		t.Fatalf("user isolation broken: user 2 got %q", tz2)
	}

	// 2. Secret encryption at rest + masked read.
	if err := mgr.Set(ctx, 1, "smtp.password", "s3cr3t-pass", false, false); err != nil {
		t.Fatalf("Set secret: %v", err)
	}
	var rawStored string
	_ = db.SQL().QueryRow(`SELECT value FROM configs WHERE scope='user:1' AND key='smtp.password'`).Scan(&rawStored)
	if strings.Contains(rawStored, "s3cr3t-pass") || !strings.HasPrefix(rawStored, "enc:v1:") {
		t.Fatalf("secret not encrypted at rest: %q", rawStored)
	}
	plain, err := mgr.GetInternal(ctx, 1, "smtp.password")
	if err != nil || plain != "s3cr3t-pass" {
		t.Fatalf("GetInternal secret failed: %q err=%v", plain, err)
	}
	masked, err := mgr.GetMasked(ctx, 1, "smtp.password")
	if err != nil || masked.Value != MaskedSecret || !masked.IsSecret {
		t.Fatalf("expected masked secret, got %+v err=%v", masked, err)
	}

	// 3. Reset reverts to global/default.
	_ = mgr.Set(ctx, 1, "llm.default_model", "Custom-7B", false, false)
	if err := mgr.Reset(ctx, 1, "llm.default_model", false, false); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	mVal, _ := mgr.GetInternal(ctx, 1, "llm.default_model")
	if mVal != "Qwen3-32B" {
		t.Fatalf("expected revert to Qwen3-32B, got %q", mVal)
	}

	// 4. Negative: invalid timezone & invalid email rejected.
	if err := mgr.Set(ctx, 1, "user.timezone", "Mars/Olympus", false, false); err == nil {
		t.Fatal("expected error for invalid timezone")
	}
	if err := mgr.Set(ctx, 1, "user.email", "not-an-email", false, false); err == nil {
		t.Fatal("expected error for invalid email")
	}

	// 5. Negative: non-admin cannot modify global config.
	if err := mgr.Set(ctx, 1, "llm.default_model", "Evil", true, false); err == nil {
		t.Fatal("expected forbidden error for non-admin global set")
	}

	// 6. Negative: mismatched encryption key returns clear decryption error.
	mgrWrongKey, _ := NewManager(db, dir, "wrong-passphrase", nil)
	if _, err := mgrWrongKey.GetInternal(ctx, 1, "smtp.password"); err == nil {
		t.Fatal("expected decryption error with wrong key")
	}
}
