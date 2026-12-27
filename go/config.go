package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ── Configuration ──────────────────────────────────────────────────

var (
	apiBase       = "https://openrouter.ai/api/v1"
	braveAPIBase  = "https://api.search.brave.com/res/v1/web/search"
	dbPath        = envDefault("DB_PATH", "./data/chatbot.db")
	adminUsername = envDefault("ADMIN_USERNAME", "admin")
	adminPassword = os.Getenv("ADMIN_PASSWORD")

	sessionTTLHrs = 24 * 7
	userCookie    = "visitor_id"
	userCookieTTL = 60 * 60 * 24 * 365

	cookieSecure = os.Getenv("COOKIE_SECURE") != "0"
	// allowedOrigins is a comma-separated CORS allowlist. Empty means
	// same-origin only (no Access-Control-Allow-Origin header is sent).
	allowedOrigins = envDefault("ALLOWED_ORIGINS", "")

	maxMessageChars = 32000
	maxChatTokens   = 8192
	maxChatMessages = 200

	host = envDefault("HOST", "")
	port = envDefault("PORT", "3310")

	// scrypt parameters (N=2^15, r=8, p=1, dklen=32).
	scryptN = 32768
	scryptR = 8
	scryptP = 1
)

func envDefault(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

var providerOrder = []string{"openrouter", "9router", "agentrouter", "airforce", "amd"}

var blockedHosts = map[string]bool{
	"localhost": true, "127.0.0.1": true, "0.0.0.0": true, "::1": true,
	"metadata.google.internal": true, "169.254.169.254": true,
	"metadata": true, "instance-data": true,
}

var blockedSuffixes = []string{".internal", ".local", ".localhost", ".home.arpa"}

var (
	rePriv10   = regexp.MustCompile(`^10\.\d+\.\d+\.\d+$`)
	rePriv192  = regexp.MustCompile(`^192\.168\.\d+\.\d+$`)
	rePriv172  = regexp.MustCompile(`^172\.(1[6-9]|2\d|3[01])\.\d+\.\d+$`)
	reLinkLocal = regexp.MustCompile(`^169\.254\.\d+\.\d+$`)
	reModelID  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:+-]*$`)
)

// validBaseURL allows only public http(s) upstreams for admin-set provider bases.
func validBaseURL(value string) bool {
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || !strings.Contains(host, ".") {
		return false
	}
	if blockedHosts[host] {
		return false
	}
	for _, suffix := range blockedSuffixes {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	if rePriv10.MatchString(host) || rePriv192.MatchString(host) || rePriv172.MatchString(host) || reLinkLocal.MatchString(host) {
		return false
	}
	return len(value) <= 300
}

// ── Time helpers ───────────────────────────────────────────────────

func nowISO() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func todayUTC() string { return time.Now().UTC().Format("2006-01-02") }

// parseISO accepts both Python's isoformat ("2024-01-01T12:00:00.123456")
// and RFC3339 ("2024-01-01T12:00:00Z").
func parseISO(s string) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01-02T15:04:05.999999999", s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01-02T15:04:05", s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

// ── ID / token helpers ──────────────────────────────────────────────

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func isValidUUID(s string) bool {
	if len(s) > 36 {
		return false
	}
	if len(s) != 36 {
		return false
	}
	// canonical 8-4-4-4-12 lowercase/uppercase hex
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randomInt(n int) int {
	if n <= 0 {
		return 0
	}
	x, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(x.Int64())
}

// ── JSON helpers ───────────────────────────────────────────────────

func jsonBytes(v interface{}) []byte {
	b, _ := json.Marshal(v)
	return b
}

func jsonString(v interface{}) string { return string(jsonBytes(v)) }

func jsonStringUnicode(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	// Go enc/json escapes <, >, & to \uXXXX but not non-ASCII; Python's
	// ensure_ascii=False also emits raw UTF-8. Fine for the frontend.
	return string(b)
}

func asString(v interface{}, fallback ...string) string {
	if v == nil {
		if len(fallback) > 0 {
			return fallback[0]
		}
		return ""
	}
	s, ok := v.(string)
	if ok {
		return s
	}
	if len(fallback) > 0 {
		return fallback[0]
	}
	return fmt.Sprintf("%v", v)
}

func asInt(v interface{}, def int) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		if err == nil {
			return i
		}
	}
	return def
}

func asFloat(v interface{}, def float64) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err == nil {
			return f
		}
	}
	return def
}

func asBool(v interface{}, def bool) bool {
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return b == "true" || b == "1"
	case float64:
		return b != 0
	}
	return def
}

func clamp01(v interface{}, def float64) float64 {
	f := asFloat(v, def)
	if f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

// ── Logging ────────────────────────────────────────────────────────

func init() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	log.SetOutput(os.Stdout)
}

func ensureDBDir() {
	dir := filepath.Dir(dbPath)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Printf("cannot create DB directory %q: %v", dir, err)
		}
	}
}
