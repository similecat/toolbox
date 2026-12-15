package mesh

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// PeerTokenClaims holds verified claims from an X-Peer-Token header.
type PeerTokenClaims struct {
	WorkerID    string
	ServiceType string
	ExpiresAt   int64
}

// VerifyPeerAuthToken performs offline HMAC-SHA256 verification of Toolbox's
// v1~<exp>~<worker_id>~<service_type>~<sig> peer token format.
func VerifyPeerAuthToken(token, secret string, now time.Time) (*PeerTokenClaims, bool) {
	token = strings.TrimSpace(token)
	secret = strings.TrimSpace(secret)
	if token == "" || secret == "" {
		return nil, false
	}
	parts := strings.Split(token, "~")
	if len(parts) != 5 || parts[0] != "v1" {
		return nil, false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return nil, false
	}
	if now.IsZero() {
		now = time.Now()
	}
	if now.Unix() > exp {
		return nil, false
	}
	workerID := parts[2]
	serviceType := parts[3]
	providedSig := parts[4]

	payload := fmt.Sprintf("v1~%d~%s~%s", exp, workerID, serviceType)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	expectedSig := hex.EncodeToString(mac.Sum(nil))

	if !hmac.Equal([]byte(providedSig), []byte(expectedSig)) {
		return nil, false
	}
	return &PeerTokenClaims{
		WorkerID:    workerID,
		ServiceType: serviceType,
		ExpiresAt:   exp,
	}, true
}

// SignPeerAuthToken creates a v1 peer token (primarily used in tests).
func SignPeerAuthToken(workerID, serviceType, secret string, exp int64) string {
	payload := fmt.Sprintf("v1~%d~%s~%s", exp, workerID, serviceType)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	sig := hex.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%s~%s", payload, sig)
}
