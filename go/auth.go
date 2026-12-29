package main

import (
	"compress/gzip"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/scrypt"
)

// ── Passwords ──────────────────────────────────────────────────────

func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := randRead(salt); err != nil {
		return "", err
	}
	dk, err := scrypt.Key([]byte(pw), salt, scryptN, scryptR, scryptP, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("scrypt$%d$%d$%d$%s$%s", scryptN, scryptR, scryptP, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

func verifyPassword(pw, stored string) bool {
	if stored == "" {
		return false
	}
	if strings.HasPrefix(stored, "scrypt$") {
		parts := strings.Split(stored, "$")
		if len(parts) != 6 {
			return false
		}
		n := asInt(parts[1], 0)
		r := asInt(parts[2], 0)
		p := asInt(parts[3], 0)
		salt, err1 := hex.DecodeString(parts[4])
		want, err2 := hex.DecodeString(parts[5])
		if err1 != nil || err2 != nil || n <= 0 || r <= 0 || p <= 0 || len(want) == 0 || n > 1<<20 || r > 64 || p > 64 {
			return false
		}
		dk, err := scrypt.Key([]byte(pw), salt, n, r, p, len(want))
		if err != nil {
			return false
		}
		return hmac.Equal(dk, want)
	}
	// legacy plain sha256 hex (kept for compatibility)
	legacy := fmt.Sprintf("%x", sha256.Sum256([]byte(pw)))
	return subtle.ConstantTimeCompare([]byte(legacy), []byte(stored)) == 1
}

func isLegacyHash(stored string) bool { return stored != "" && !strings.HasPrefix(stored, "scrypt$") }

// ── Cookies / visitor ──────────────────────────────────────────────

func getVisitorID(r *http.Request) string {
	if c, err := r.Cookie(userCookie); err == nil {
		vid := strings.TrimSpace(c.Value)
		if isValidUUID(vid) {
			return vid
		}
	}
	return newUUID()
}

func setVisitorCookie(w http.ResponseWriter, vid string) {
	http.SetCookie(w, &http.Cookie{
		Name: userCookie, Value: vid, Path: "/", MaxAge: userCookieTTL,
	HttpOnly: false, SameSite: http.SameSiteLaxMode,
	})
}

func getAdminToken(r *http.Request) string {
	if c, err := r.Cookie("admin_token"); err == nil && c.Value != "" {
		return c.Value
	}
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

func validateAdminToken(token string) bool {
	if token == "" {
		return false
	}
	var expires string
	if err := db.QueryRow(`SELECT expires_at FROM auth_tokens WHERE token=?`, token).Scan(&expires); err != nil {
		return false
	}
	t, ok := parseISO(expires)
	return ok && time.Now().UTC().Before(t)
}

func adminUsernameForToken(token string) string {
	var user string
	if err := db.QueryRow(`SELECT username FROM auth_tokens WHERE token=?`, token).Scan(&user); err != nil {
		return ""
	}
	return user
}

func isTLS(r *http.Request) bool {
	if p := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); p != "" {
		return strings.EqualFold(p, "https")
	}
	return r.TLS != nil
}

func loginClientKey(r *http.Request, username string) string {
	ip := clientIP(r)
	return truncate(username, 64) + "|" + ip
}

type loginFails struct {
	mu     sync.Mutex
	byKey  map[string][]time.Time
}

var loginState = &loginFails{byKey: map[string][]time.Time{}}

const (
	loginMaxFails    = 5
	loginWindowSec   = 300
	loginBlockSec    = 300
)

func loginThrottled(key string) bool {
	loginState.mu.Lock()
	defer loginState.mu.Unlock()
	now := time.Now()
	fails := []time.Time{}
	for _, t := range loginState.byKey[key] {
		if now.Sub(t) < time.Duration(loginWindowSec)*time.Second {
			fails = append(fails, t)
		}
	}
	loginState.byKey[key] = fails
	return len(fails) >= loginMaxFails
}

func loginRecordFail(key string) {
	loginState.mu.Lock()
	defer loginState.mu.Unlock()
	loginState.byKey[key] = append(loginState.byKey[key], time.Now())
}

func loginClearFails(key string) {
	loginState.mu.Lock()
	defer loginState.mu.Unlock()
	delete(loginState.byKey, key)
}

// ── Security headers + gzip + dashboard no-store ───────────────────

var gzipWriterPool = sync.Pool{
	New: func() interface{} {
		return gzip.NewWriter(nil)
	},
}

const contentSecurityPolicy = "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; media-src 'self' blob:; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'self'"

type gzipWriter struct {
	http.ResponseWriter
	gz        *gzip.Writer
	wroteHead bool
	wroteBody bool
	status    int
}

func (g *gzipWriter) WriteHeader(code int) {
	if !g.wroteHead {
		g.wroteHead = true
		g.status = code
		if code == http.StatusNotModified || code == http.StatusNoContent || code < 200 {
			g.ResponseWriter.Header().Del("Content-Encoding")
			g.ResponseWriter.Header().Del("Vary")
		}
		g.ResponseWriter.WriteHeader(code)
	}
}

func (g *gzipWriter) Write(p []byte) (int, error) {
	if !g.wroteHead {
		g.WriteHeader(http.StatusOK)
	}
	g.wroteBody = true
	return g.gz.Write(p)
}

func (g *gzipWriter) Flush() {
	if !g.wroteHead {
		g.WriteHeader(http.StatusOK)
	}
	_ = g.gz.Flush()
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *gzipWriter) CloseNotify() <-chan bool {
	if cn, ok := g.ResponseWriter.(http.CloseNotifier); ok {
		return cn.CloseNotify()
	}
	return nil
}

// originAllowed reports whether the request's Origin header is permitted.
// Requests without an Origin header (same-origin GETs, curl, mobile apps) and
// same-origin browser requests (where Origin's host matches Host / X-Forwarded-Host)
// are allowed; cross-origin requests require ALLOWED_ORIGINS.
func originAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	if u, err := url.Parse(origin); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		if strings.EqualFold(u.Host, strings.TrimSpace(r.Host)) {
			return true
		}
		if xfHost := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); xfHost != "" {
			if strings.EqualFold(u.Host, xfHost) {
				return true
			}
		}
	}
	if allowedOrigins == "" {
		return false
	}
	for _, o := range strings.Split(allowedOrigins, ",") {
		if strings.TrimSpace(o) != "" && strings.EqualFold(strings.TrimSpace(o), origin) {
			return true
		}
	}
	return false
}

// hasValidCSRF checks the double-submit token for state-changing requests.
// The frontend reads the non-HttpOnly csrf_token cookie and echoes it in the
// X-CSRF-Token header. Requests from non-browser clients without an Origin
// header (e.g. curl with a Bearer token) are not subject to this check.
func hasValidCSRF(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return true
	}
	if r.Header.Get("Origin") == "" {
		return true // non-browser client; Bearer auth still required for admin routes
	}
	cookie, err := r.Cookie("csrf_token")
	if err != nil || cookie.Value == "" {
		return false
	}
	header := r.Header.Get("X-CSRF-Token")
	return header != "" && subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(header)) == 1
}

func securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
		}
		h := w.Header()
		if !originAllowed(r) {
			writeHTTPError(w, http.StatusForbidden, "Origin not allowed", nil)
			return
	}
		if allowedOrigins != "" {
			if o := r.Header.Get("Origin"); o != "" {
				h.Set("Access-Control-Allow-Origin", o)
				h.Set("Vary", "Origin")
				h.Set("Access-Control-Allow-Credentials", "true")
			}
		}
		if r.Method == http.MethodOptions {
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-CSRF-Token")
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
	}
		if !hasValidCSRF(r) {
			writeHTTPError(w, http.StatusForbidden, "CSRF token missing or invalid", nil)
			return
	}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if c, err := r.Cookie("csrf_token"); err != nil || c.Value == "" {
				http.SetCookie(w, &http.Cookie{Name: "csrf_token", Value: randomToken(24), Path: "/",
					MaxAge: userCookieTTL, HttpOnly: false, SameSite: http.SameSiteLaxMode, Secure: cookieSecure})
			}
		}
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin")
		h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		h.Set("Permissions-Policy", "geolocation=(), microphone=(), camera=(), interest-cohort=()")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		if r.URL.Path == "/api/admin/dashboard" {
			h.Set("Cache-Control", "no-store")
		}
		// Never gzip SSE or fonts/images — buffering would break streaming.
		// "/" is served pre-compressed directly by rootHandler.
		acceptsGzip := strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
		cand := strings.HasPrefix(r.URL.Path, "/api/") ||
			strings.HasPrefix(r.URL.Path, "/_") || strings.HasSuffix(r.URL.Path, ".css")
		if acceptsGzip && cand && r.Method == http.MethodGet {
			h.Set("Content-Encoding", "gzip")
			h.Set("Vary", "Accept-Encoding")
			h.Del("Content-Length")
			gw := gzipWriterPool.Get().(*gzip.Writer)
			gw.Reset(w)
			gz := gzipWriter{ResponseWriter: w, gz: gw}
			defer func() {
				if gz.wroteBody {
					_ = gz.gz.Close()
				}
				gw.Reset(nil)
				gzipWriterPool.Put(gw)
			}()
			next.ServeHTTP(&gz, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func randRead(b []byte) (int, error) { return rand.Read(b) }
