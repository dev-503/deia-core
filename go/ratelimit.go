package main

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Fixed-window per-IP rate limiter, equivalent to the old nginx limit_req
// zones (pages 120r/m, api 30r/m, chat 20r/m). In-process, so it is correct
// for the single-instance deployment this project uses.
type rateBucket struct {
	windowStart time.Time
	count       int
}

type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*rateBucket
	limit   int
	window  time.Duration
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{buckets: make(map[string]*rateBucket), limit: limit, window: window}
}

func (rl *rateLimiter) allow(key string) bool {
	now := time.Now()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	b := rl.buckets[key]
	if b == nil || now.Sub(b.windowStart) >= rl.window {
		b = &rateBucket{windowStart: now}
		rl.buckets[key] = b
		// Opportunistic cleanup keeps the map bounded.
		if len(rl.buckets) > 8192 {
			for k, v := range rl.buckets {
				if now.Sub(v.windowStart) >= rl.window*2 {
					delete(rl.buckets, k)
				}
			}
		}
	}
	if b.count >= rl.limit {
		return false
	}
	b.count++
	return true
}

var (
	pagesLimiter = newRateLimiter(120, time.Minute)
	apiLimiter   = newRateLimiter(30, time.Minute)
	chatLimiter  = newRateLimiter(20, time.Minute)
)

func clientIP(r *http.Request) string {
	// Prefer Cloudflare / reverse-proxy headers, set by Caddy.
	for _, h := range []string{"CF-Connecting-IP", "X-Real-IP"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
	}
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
	limiter := pagesLimiter
		switch {
		case strings.HasPrefix(path, "/api/chat"), strings.HasPrefix(path, "/api/roundtable"), strings.HasPrefix(path, "/api/business/roundtable"):
			limiter = chatLimiter
		case strings.HasPrefix(path, "/api/"):
			limiter = apiLimiter
		case strings.HasPrefix(path, "/fonts/"):
			// Immutable/cacheable fonts must never be rate-limited.
			next.ServeHTTP(w, r)
			return
		}
		if !limiter.allow(clientIP(r)) {
			w.Header().Set("Retry-After", "60")
			writeHTTPError(w, http.StatusTooManyRequests, "Too many requests", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}
