package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"click-server/internal/db"
)

const pairingAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

type contextKey string

const deviceContextKey contextKey = "authenticated_device"

// WithDevice stores the authenticated device in the request context.
func WithDevice(ctx context.Context, dev *db.Device) context.Context {
	return context.WithValue(ctx, deviceContextKey, dev)
}

// DeviceFromContext retrieves the authenticated device from the request context.
func DeviceFromContext(ctx context.Context) (*db.Device, bool) {
	dev, ok := ctx.Value(deviceContextKey).(*db.Device)
	return dev, ok && dev != nil
}

// GenerateRandomHex generates n random bytes encoded as lowercase hex.
func GenerateRandomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// GenerateDeviceToken returns a 256-bit (64 lowercase hex chars) opaque bearer token.
func GenerateDeviceToken() (string, error) {
	return GenerateRandomHex(32)
}

// GenerateDeviceID returns a unique device identifier prefixed with dev_.
func GenerateDeviceID() (string, error) {
	h, err := GenerateRandomHex(8)
	if err != nil {
		return "", err
	}
	return "dev_" + h, nil
}

// GeneratePairingID returns a unique pairing record identifier prefixed with pair_.
func GeneratePairingID() (string, error) {
	h, err := GenerateRandomHex(8)
	if err != nil {
		return "", err
	}
	return "pair_" + h, nil
}

// GenerateUploadID returns a unique upload identifier prefixed with upl_.
func GenerateUploadID() (string, error) {
	h, err := GenerateRandomHex(12)
	if err != nil {
		return "", err
	}
	return "upl_" + h, nil
}

// SHA256Hex returns the lowercase hex SHA-256 digest of input.
func SHA256Hex(input string) string {
	sum := sha256.Sum256([]byte(input))
	return hex.EncodeToString(sum[:])
}

// NormalizePairingCode trims whitespace, uppercases, and strips hyphens.
func NormalizePairingCode(code string) string {
	trimmed := strings.TrimSpace(code)
	upper := strings.ToUpper(trimmed)
	return strings.ReplaceAll(upper, "-", "")
}

// GeneratePairingCode creates an unambiguous 8-character code formatted as XXXX-XXXX
// along with its normalized XXXXXXXX form.
func GeneratePairingCode() (displayCode string, normalized string, err error) {
	max := big.NewInt(int64(len(pairingAlphabet)))
	chars := make([]byte, 8)
	for i := range chars {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", "", err
		}
		chars[i] = pairingAlphabet[n.Int64()]
	}
	normalized = string(chars)
	displayCode = normalized[:4] + "-" + normalized[4:]
	return displayCode, normalized, nil
}

// IsValidSHA256Hex reports whether s is a 64-character hexadecimal string.
func IsValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// RateLimiter enforces a sliding-window per-IP attempt limit.
type RateLimiter struct {
	mu          sync.Mutex
	maxAttempts int
	window      time.Duration
	attempts    map[string][]time.Time
}

// NewRateLimiter creates a per-IP sliding-window rate limiter.
func NewRateLimiter(maxAttempts int, window time.Duration) *RateLimiter {
	return &RateLimiter{
		maxAttempts: maxAttempts,
		window:      window,
		attempts:    make(map[string][]time.Time),
	}
}

// Allow checks and records an attempt for the given IP at the current time.
func (r *RateLimiter) Allow(ip string) bool {
	return r.AllowAt(ip, time.Now())
}

// AllowAt checks and records an attempt for the given IP at a specific timestamp.
func (r *RateLimiter) AllowAt(ip string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	cutoff := now.Add(-r.window)
	history := r.attempts[ip]
	kept := history[:0]
	for _, ts := range history {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}

	if len(kept) >= r.maxAttempts {
		r.attempts[ip] = kept
		return false
	}

	kept = append(kept, now)
	r.attempts[ip] = kept

	// Opportunistically prune stale IPs if map grows.
	if len(r.attempts) > 1024 {
		for k, v := range r.attempts {
			if len(v) == 0 || !v[len(v)-1].After(cutoff) {
				delete(r.attempts, k)
			}
		}
	}

	return true
}

// ClientIP extracts the remote IP address without port.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}

// BearerMiddleware validates Authorization: Bearer <token> against active devices.
func BearerMiddleware(database *db.DB, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		const prefix = "Bearer "
		if len(authHeader) <= len(prefix) || !strings.EqualFold(authHeader[:len(prefix)], prefix) {
			writeUnauthorized(w)
			return
		}

		rawToken := strings.TrimSpace(authHeader[len(prefix):])
		if rawToken == "" {
			writeUnauthorized(w)
			return
		}

		tokenHash := SHA256Hex(rawToken)
		dev, err := database.AuthenticateDevice(r.Context(), tokenHash, time.Now().UTC())
		if err != nil {
			writeUnauthorized(w)
			return
		}

		next.ServeHTTP(w, r.WithContext(WithDevice(r.Context(), dev)))
	})
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error": "Invalid or revoked device token.",
	})
}
