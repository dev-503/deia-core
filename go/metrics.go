package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ── Response cache (TTL 6h + LRU 200) ───────────────────────────────

const (
	cacheTTLSec   = 6 * 3600
	cacheMax      = 200
	cacheTextMax  = 100000
)

type cacheEntry struct {
	ts  time.Time
	val interface{}
}

var (
	cacheMu sync.Mutex
	respCache = map[string]*cacheEntry{}
	cacheOrder []string // least-recently-used first
)

func cacheKey(parts ...interface{}) string {
	b, _ := json.Marshal(parts)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func cacheGet(key string) interface{} {
	if key == "" {
		return nil
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	e, ok := respCache[key]
	if !ok {
		return nil
	}
	if time.Since(e.ts) > cacheTTLSec*time.Second {
		delete(respCache, key)
		removeCacheOrder(key)
		return nil
	}
	e.ts = time.Now()
	removeCacheOrder(key)
	cacheOrder = append(cacheOrder, key)
	return e.val
}

func cachePut(key string, value interface{}) {
	if key == "" || value == nil {
		return
	}
	if m, ok := value.(map[string]interface{}); ok {
		if s, ok := m["text"].(string); ok && len(s) > cacheTextMax {
			return
		}
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	now := time.Now()
	for k, e := range respCache {
		if now.Sub(e.ts) > cacheTTLSec*time.Second {
			delete(respCache, k)
			removeCacheOrder(k)
		}
	}
	if _, exists := respCache[key]; !exists {
		for len(cacheOrder) >= cacheMax {
			oldest := cacheOrder[0]
			cacheOrder = cacheOrder[1:]
			delete(respCache, oldest)
		}
	}
	respCache[key] = &cacheEntry{ts: now, val: value}
	removeCacheOrder(key)
	cacheOrder = append(cacheOrder, key)
}

func removeCacheOrder(key string) {
	for i, k := range cacheOrder {
		if k == key {
			cacheOrder = append(cacheOrder[:i], cacheOrder[i+1:]...)
			return
		}
	}
}

// ── API metrics ─────────────────────────────────────────────────────

var metricCodes = map[string]bool{
	"none": true, "http_error": true, "rate_limited": true, "upstream_auth": true,
	"upstream_timeout": true, "upstream_unavailable": true, "transport_error": true,
	"invalid_response": true, "upstream_error": true, "truncated": true,
	"content_filter": true, "cancelled": true, "incomplete_stream": true, "internal_error": true,
}

type apiAttempt struct {
	source       string
	provider     string
	model        string
	createdAt    string
	started      time.Time
	code         string
	outcome      string
	status       interface{}
	promptTokens interface{}
	completionTokens interface{}
	totalTokens  interface{}
	saved        bool
	textParts   []string
	textLen      int
	textOverflow bool
	mu           sync.Mutex
}

func newAPIAttempt(source, provider, model, key string) *apiAttempt {
	if !map[string]bool{"chat": true, "roundtable": true, "business": true}[source] {
		source = "roundtable"
	}
	if !map[string]bool{"openrouter": true, "9router": true, "agentrouter": true, "airforce": true, "amd": true}[provider] {
		provider = "unknown"
	}
	return &apiAttempt{
		source: source, provider: provider, model: metricModel(model, key),
		createdAt: nowISO(), started: time.Now(), code: "none", outcome: "success",
	}
}

func (a *apiAttempt) fail(code string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !metricCodes[code] {
		code = "internal_error"
	}
	a.code = code
	if code == "cancelled" {
		a.outcome = "cancelled"
	} else {
		a.outcome = "error"
	}
}

func (a *apiAttempt) failIfNone(code string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.code == "none" {
		if !metricCodes[code] {
			code = "internal_error"
		}
		a.code = code
		if code == "cancelled" {
			a.outcome = "cancelled"
		} else {
			a.outcome = "error"
		}
	}
}

func (a *apiAttempt) getCode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.code
}

func (a *apiAttempt) observe(data interface{}) {
	m, ok := data.(map[string]interface{})
	if !ok {
		a.fail("invalid_response")
		return
	}
	if usage, ok := m["usage"].(map[string]interface{}); ok {
		for name, dst := range map[string]*interface{}{
			"prompt_tokens": &a.promptTokens, "completion_tokens": &a.completionTokens, "total_tokens": &a.totalTokens,
		} {
			if v, ok := usage[name].(float64); ok && v >= 0 && v <= 9223372036854775807 && v == float64(int64(v)) {
				*dst = int64(v)
			}
		}
	}
	if _, has := m["error"]; has {
		a.fail("upstream_error")
	}
	choices, _ := m["choices"].([]interface{})
	for _, c := range choices {
		ch, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		switch asString(ch["finish_reason"]) {
		case "length":
			a.fail("truncated")
		case "content_filter":
			a.fail("content_filter")
		case "error":
			a.fail("upstream_error")
		}
		if msg, ok := ch["message"].(map[string]interface{}); ok && msg["refusal"] != nil && asString(msg["refusal"]) != "" {
			a.fail("content_filter")
		}
		chunks := []interface{}{}
		if d, ok := ch["delta"].(map[string]interface{}); ok {
			chunks = append(chunks, d)
		}
		if msg, ok := ch["message"].(map[string]interface{}); ok {
			chunks = append(chunks, msg)
		}
		for _, ch2 := range chunks {
			if mm, ok := ch2.(map[string]interface{}); ok {
				if s, ok := mm["content"].(string); ok && s != "" {
					a.mu.Lock()
					if !a.textOverflow {
						a.textParts = append(a.textParts, s)
						a.textLen += len(s)
						if a.textLen > cacheTextMax {
							a.textParts = nil
							a.textOverflow = true
						}
					}
					a.mu.Unlock()
				}
			}
		}
	}
}

func (a *apiAttempt) fullText() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return strings.Join(a.textParts, "")
}

func (a *apiAttempt) finish() {
	if a.saved {
		return
	}
	a.saved = true
	duration := time.Since(a.started).Seconds() * 1000
	if duration < 0 {
		duration = 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, err := db.Exec(
		`INSERT INTO api_metrics (created_at,source,provider,model,outcome,status,error_code,duration_ms,prompt_tokens,completion_tokens,total_tokens) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		a.createdAt, a.source, a.provider, a.model, a.outcome, a.status, a.code, duration,
		a.promptTokens, a.completionTokens, a.totalTokens)
	if err != nil {
		log.Printf("metric write: %v", err)
	}
	metricCleanup()
}

func metricModel(model, key string) string {
	if model == "" || !reModelID.MatchString(model) {
		return "unknown"
	}
	if strings.Contains(model, "://") || regexp.MustCompile(`\d+\.\d+\.\d+\.\d+`).MatchString(model) ||
		strings.HasPrefix(model, "sk-") || strings.HasPrefix(model, "sk_") || (key != "" && strings.Contains(model, key)) {
		return "unknown"
	}
	if len(model) > 128 {
		return model[:128]
	}
	return model
}

func metricHTTPCode(status int) string {
	switch {
	case status == 429:
		return "rate_limited"
	case status == 401 || status == 403:
		return "upstream_auth"
	case status == 408 || status == 504:
		return "upstream_timeout"
	case status >= 500:
		return "upstream_unavailable"
	default:
		return "http_error"
	}
}

func metricProviderForBase(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return "unknown"
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "unknown"
	}
	reg := providerRegistry()
	for _, n := range providerOrder {
		p, err := url.Parse(reg[n].Base)
		if err == nil && strings.ToLower(p.Hostname()) == host {
			return n
		}
	}
	return "unknown"
}

// ── Secret scrubbing ─────────────────────────────────────────────────

var scrubPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(sk[-_][A-Za-z0-9._\-]{6,})`),
	regexp.MustCompile(`(?i)\b(af[-_][A-Za-z0-9._\-]{6,})`),
	regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-]{8,}`),
	regexp.MustCompile(`(?i)((?:api[_-]?key|token|secret|authorization)["'\s:=]{1,4})[A-Za-z0-9._\-]{8,}`),
}

func scrub(value string, secrets ...string) string {
	text := value
	for _, s := range secrets {
		if len(s) >= 6 {
			text = strings.ReplaceAll(text, s, "[redacted]")
		}
	}
	for _, pat := range scrubPatterns {
		text = pat.ReplaceAllStringFunc(text, func(m string) string {
			// Keep the capture-group prefix (e.g. "Bearer ") where present.
			sub := pat.FindStringSubmatch(m)
			if len(sub) > 1 && sub[1] != "" {
				return sub[1] + "[redacted]"
			}
			return "[redacted]"
		})
	}
	if len(text) > 500 {
		return text[:500]
	}
	return text
}

// ── Web search helpers ───────────────────────────────────────────────

func braveSearch(query, key string, count int) (string, error) {
	u, _ := url.Parse(braveAPIBase)
	q := u.Query()
	q.Set("q", query)
	q.Set("count", fmt.Sprint(count))
	q.Set("search_lang", "en")
	q.Set("country", "US")
	u.RawQuery = q.Encode()
	req, _ := http.NewRequest(http.MethodGet, u.String(), nil)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", key)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("Brave Search error %d", resp.StatusCode)
	}
	var data struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return "", err
	}
	if len(data.Web.Results) == 0 {
		return "No web results found.", nil
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("Web search results for: %s\n", query))
	for i, r := range data.Web.Results {
		if i >= count {
			break
		}
		lines = append(lines, fmt.Sprintf("[%d] %s\nURL: %s\n%s\n", i+1, r.Title, r.URL, r.Description))
	}
	return strings.Join(lines, "\n"), nil
}

func serperSearch(query, key string, count int) (string, error) {
	payload := map[string]interface{}{"q": query, "num": count}
	b, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, "https://google.serper.dev/search", strings.NewReader(string(b)))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-KEY", key)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("Serper Search error %d", resp.StatusCode)
	}
	var data struct {
		Organic []struct {
			Title   string `json:"title"`
			Link    string `json:"link"`
			Snippet string `json:"snippet"`
		} `json:"organic"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return "", err
	}
	if len(data.Organic) == 0 {
		return "No web results found.", nil
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("Web search results for: %s\n", query))
	for i, r := range data.Organic {
		if i >= count {
			break
		}
		lines = append(lines, fmt.Sprintf("[%d] %s\nURL: %s\n%s\n", i+1, r.Title, r.Link, r.Snippet))
	}
	return strings.Join(lines, "\n"), nil
}

func keenableSearch(query, key string, count int) (string, error) {
	if count <= 0 {
		count = 5
	}
	endpoint := "https://api.keenable.ai/v1/search/public"
	if key != "" {
		endpoint = "https://api.keenable.ai/v1/search"
	}
	payload := map[string]interface{}{
		"query":              query,
		"max_results":        count,
		"snippet_max_length": 400,
	}
	b, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(string(b)))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("X-API-Key", key)
	} else {
		req.Header.Set("X-Keenable-Title", "Deia AI Chatbot")
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("Keenable Search error %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	var data struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Snippet string `json:"snippet"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return "", err
	}
	if len(data.Results) == 0 {
		return "No web results found.", nil
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("Web search results for: %s\n", query))
	for i, r := range data.Results {
		if i >= count {
			break
		}
		lines = append(lines, fmt.Sprintf("[%d] %s\nURL: %s\n%s\n", i+1, r.Title, r.URL, r.Snippet))
	}
	return strings.Join(lines, "\n"), nil
}
