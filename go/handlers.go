package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ── Static root ─────────────────────────────────────────────────────

var (
	htmlBody     []byte
	htmlBodyGzip []byte
	htmlETag     string

	fontCacheMu sync.RWMutex
	fontCache   = map[string][]byte{}
)

func loadHTML() {
	b, err := readFileSelf("index.html")
	if err != nil {
		log.Printf("cannot load index.html: %v", err)
		htmlBody = []byte("<!doctype html><title>Chatbot</title>")
	} else {
		htmlBody = b
	}
	var buf bytes.Buffer
	if gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression); err == nil {
		_, _ = gz.Write(htmlBody)
		if gz.Close() == nil {
			htmlBodyGzip = buf.Bytes()
		}
	}
	sum := sha256.Sum256(htmlBody)
	htmlETag = `"` + hex.EncodeToString(sum[:])[:20] + `"`
}

func rootHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, no-cache, must-revalidate")
	w.Header().Set("ETag", htmlETag)
	w.Header().Set("Vary", "Accept-Encoding")
	if r.Header.Get("If-None-Match") == htmlETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if len(htmlBodyGzip) > 0 && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(htmlBodyGzip)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(htmlBodyGzip)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(htmlBody)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(htmlBody)
}

func visitorHandler(w http.ResponseWriter, r *http.Request) {
	// Double-submit CSRF token: readable by JS, echoed in X-CSRF-Token.
	if c, err := r.Cookie("csrf_token"); err != nil || c.Value == "" {
		http.SetCookie(w, &http.Cookie{Name: "csrf_token", Value: randomToken(24), Path: "/", MaxAge: userCookieTTL,
			HttpOnly: false, SameSite: http.SameSiteLaxMode, Secure: cookieSecure})
	}
	vid := getVisitorID(r)
	setVisitorCookie(w, vid)
	writeJSON(w, http.StatusOK, map[string]interface{}{"visitor_id": vid})
}

func fontHandler(w http.ResponseWriter, r *http.Request) {
	fname := strings.TrimPrefix(r.URL.Path, "/fonts/")
	media := ""
	switch fname {
	case "Arad-VF.woff2":
		media = "font/woff2"
	case "Arad-VF.ttf":
		media = "font/ttf"
	default:
		http.NotFound(w, r)
		return
	}
	fontCacheMu.RLock()
	b, cached := fontCache[fname]
	fontCacheMu.RUnlock()
	if !cached {
		var err error
		b, err = readFileSelf(fname)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		fontCacheMu.Lock()
		fontCache[fname] = b
		fontCacheMu.Unlock()
	}
	w.Header().Set("Content-Type", media)
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

// ── Quota & roundtable config ───────────────────────────────────────

func rtQuotaHandler(w http.ResponseWriter, r *http.Request) {
	vid := getVisitorID(r)
	setVisitorCookie(w, vid)
	used, limit := orQuotaPeek()
	remaining := interface{}(nil)
	if limit > 0 {
		v := limit - used
		if v < 0 {
			v = 0
		}
		remaining = v
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"used": used, "limit": limit, "remaining": remaining})
}

func rtConfigHandler(w http.ResponseWriter, r *http.Request) {
	vid := getVisitorID(r)
	setVisitorCookie(w, vid)
	s := allSettings()
	reg := providerRegistry()
	pool := configuredProviders(reg)
	catalog := rtModelCatalog()

	// Curated models first.
	byProvider := map[string][]interface{}{}
	allModels := []interface{}{}
	seen := map[string]bool{}
	for _, m := range catalog {
		key := m.Provider + "/" + m.ModelID
		if seen[key] {
			continue
		}
		seen[key] = true
		row := modelJSON(m)
		allModels = append(allModels, row)
		byProvider[m.Provider] = append(byProvider[m.Provider], row)
	}
	// OpenRouter popular free models.
	for _, m := range openRouterPopular {
		key := m["provider"].(string) + "/" + m["model_id"].(string)
		if seen[key] {
			continue
		}
		seen[key] = true
		allModels = append(allModels, m)
		byProvider["openrouter"] = append(byProvider["openrouter"], m)
	}
	// Live-discovered models.
	for _, name := range pool {
		for _, mid := range peekModels(name) {
			key := name + "/" + mid
			if seen[key] {
				continue
		}
			seen[key] = true
			label := modelLabel(mid)
			row := map[string]interface{}{
				"provider": name, "model_id": mid,
				"display_name": label, "short_label": label,
				"enabled": true, "roundtable_enabled": true, "moderator_enabled": true,
				"priority": 500, "live": true,
			}
			allModels = append(allModels, row)
			byProvider[name] = append(byProvider[name], row)
		}
	}
	for p, group := range byProvider {
		sorted := append([]interface{}{}, group...)
		for i := 1; i < len(sorted); i++ {
			for j := i; j > 0 && modelPriority(sorted[j]) < modelPriority(sorted[j-1]); j-- {
				sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
			}
		}
		byProvider[p] = sorted
	}
	bizDefaults := map[string]interface{}{}
	for _, role := range []string{"logical", "creative", "risk"} {
		provider := strings.TrimSpace(s["biz_"+role+"_provider"])
		model := strings.TrimSpace(s["biz_"+role+"_model"])
		if model != "" && inProviderOrder(provider) {
			bizDefaults["business_"+role] = map[string]interface{}{"provider": provider, "model_id": model}
		}
	}
	roles := []interface{}{}
	for _, k := range sortedRoleKeys() {
		desc := rtRoles[k]
		label := desc
		if i := strings.Index(desc, " — "); i >= 0 {
			label = desc[:i]
		}
		roles = append(roles, map[string]interface{}{"id": k, "label": label})
	}
	modes := []interface{}{}
	for k := range rtModes {
		modes = append(modes, k)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"enabled": s["rt_enabled"] == "true",
		"providers": pool,
		"models": allModels,
		"models_by_provider": byProvider,
		"min_agents": asInt(s["rt_min_agents"], 2),
		"max_agents": asInt(s["rt_max_agents"], 4),
		"default_rounds": asInt(s["rt_default_rounds"], 3),
		"default_model": s["or_model"],
		"business_defaults": bizDefaults,
		"roles": roles,
		"modes": modes,
	})
}

func modelPriority(v interface{}) int {
	if m, ok := v.(map[string]interface{}); ok {
		return asInt(m["priority"], 500)
	}
	return 500
}

func inProviderOrder(name string) bool {
	for _, p := range providerOrder {
		if p == name {
			return true
		}
	}
	return false
}

func sortedRoleKeys() []string {
	out := []string{}
	for k := range rtRoles {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

var openRouterPopular = []map[string]interface{}{
	{"provider": "openrouter", "model_id": "nvidia/nemotron-3-ultra-550b-a55b:free", "display_name": "Nemotron 3 Ultra 550B", "short_label": "Nemotron 550B", "enabled": true, "roundtable_enabled": true, "moderator_enabled": true, "priority": 1},
	{"provider": "openrouter", "model_id": "poolside/laguna-s-2.1:free", "display_name": "Laguna S 2.1", "short_label": "Laguna 2.1", "enabled": true, "roundtable_enabled": true, "moderator_enabled": true, "priority": 2},
	{"provider": "openrouter", "model_id": "liquid/lfm-2.5-2.6b:free", "display_name": "LFM 2.5 2.6B", "short_label": "LFM 2.6B", "enabled": true, "roundtable_enabled": true, "moderator_enabled": true, "priority": 3},
	{"provider": "openrouter", "model_id": "google/gemma-4-26b-a4b-it:free", "display_name": "Gemma 4 26B", "short_label": "Gemma 26B", "enabled": true, "roundtable_enabled": true, "moderator_enabled": true, "priority": 4},
	{"provider": "openrouter", "model_id": "z-ai/glm-5.2:free", "display_name": "GLM 5.2", "short_label": "GLM 5.2", "enabled": true, "roundtable_enabled": true, "moderator_enabled": true, "priority": 5},
	{"provider": "openrouter", "model_id": "openai/gpt-oss-20b:free", "display_name": "GPT-OSS 20B", "short_label": "GPT-OSS 20B", "enabled": true, "roundtable_enabled": true, "moderator_enabled": true, "priority": 6},
	{"provider": "openrouter", "model_id": "google/gemma-4-31b-it:free", "display_name": "Gemma 4 31B", "short_label": "Gemma 31B", "enabled": true, "roundtable_enabled": true, "moderator_enabled": true, "priority": 7},
	{"provider": "openrouter", "model_id": "liquid/lfm-2.5-embedding-350m:free", "display_name": "LFM Embedding 350M", "short_label": "LFM Embed 350M", "enabled": true, "roundtable_enabled": true, "moderator_enabled": false, "priority": 8},
}

// ── Live model discovery ────────────────────────────────────────────

var (
	modelsCacheMu sync.Mutex
	modelsCache   = map[string]struct {
		ts  time.Time
		ids []string
	}{}
)

func peekModels(provider string) []string {
	modelsCacheMu.Lock()
	defer modelsCacheMu.Unlock()
	if e, ok := modelsCache[provider]; ok {
		return append([]string{}, e.ids...)
	}
	return []string{}
}

func modelLabel(modelID string) string {
	base := modelID
	if i := strings.Index(base, ":"); i >= 0 {
		base = base[:i]
	}
	tail := base
	if i := strings.LastIndex(base, "/"); i >= 0 {
		tail = base[i+1:]
	}
	words := regexp.MustCompile(`[-_.]+`).Split(tail, -1)
	pretty := ""
	for _, w := range words {
		if w == "" {
			continue
	}
		if w == strings.ToUpper(w) && anyLetter(w) {
			pretty += w
		} else {
			pretty += strings.ToUpper(w[:1]) + strings.ToLower(w[1:])
		}
	}
	if pretty == "" {
		pretty = tail
	}
	if len(pretty) > 24 {
		return pretty[:24]
	}
	return pretty
}

func anyLetter(s string) bool {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return true
		}
	}
	return false
}

func fetchProviderModels(provider, base, key string) ([]string, error) {
	req, _ := http.NewRequest(http.MethodGet, strings.TrimRight(base, "/")+"/models", nil)
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var data interface{}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	return parseModelsPayload(data), nil
}

func parseModelsPayload(data interface{}) []string {
	items := []interface{}{}
	switch v := data.(type) {
	case []interface{}:
		items = v
	case map[string]interface{}:
		for _, k := range []string{"data", "models", "result"} {
			if a, ok := v[k].([]interface{}); ok {
				items = a
				break
			}
		}
	}
	out := []string{}
	seen := map[string]bool{}
	for _, it := range items {
		mid := ""
		switch v := it.(type) {
		case string:
			mid = v
		case map[string]interface{}:
			for _, k := range []string{"id", "model", "name", "slug"} {
				if s, ok := v[k].(string); ok && s != "" {
					mid = s
					break
				}
			}
		}
		if mid == "" || len(mid) > 128 || !reModelID.MatchString(mid) || seen[mid] {
			continue
		}
		seen[mid] = true
		out = append(out, mid)
	}
	return out
}

func warmModels() {
	go func() {
		reg := providerRegistry()
		pool := configuredProviders(reg)
		for _, name := range pool {
			p := reg[name]
			ids, err := fetchProviderModels(name, p.Base, p.Key)
			if err != nil {
				log.Printf("Model discovery failed for %s: %v", name, err)
				continue
			}
			if len(ids) > 400 {
				ids = ids[:400]
			}
			modelsCacheMu.Lock()
			modelsCache[name] = struct {
				ts  time.Time
				ids []string
			}{time.Now(), ids}
			modelsCacheMu.Unlock()
		}
	}()
}

func rtModelsRefresh(w http.ResponseWriter, r *http.Request) {
	modelsCacheMu.Lock()
	modelsCache = map[string]struct {
		ts  time.Time
		ids []string
	}{}
	modelsCacheMu.Unlock()
	reg := providerRegistry()
	pool := configuredProviders(reg)
	counts := map[string]int{}
	// warm synchronously so the refresh response has meaningful counts
	for _, name := range pool {
		p := reg[name]
		ids, err := fetchProviderModels(name, p.Base, p.Key)
		if err == nil {
			if len(ids) > 400 {
				ids = ids[:400]
			}
			modelsCacheMu.Lock()
			modelsCache[name] = struct {
				ts  time.Time
				ids []string
			}{time.Now(), ids}
			modelsCacheMu.Unlock()
			counts[name] = len(ids)
		} else {
			counts[name] = 0
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "providers": pool, "counts": counts})
}

// ── Admin auth ──────────────────────────────────────────────────────

func adminLogin(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body == nil {
		writeHTTPError(w, http.StatusBadRequest, "بدنهٔ درخواست نامعتبر است", nil)
		return
	}
	username := strings.TrimSpace(asString(body["username"], ""))
	password, ok := body["password"].(string)
	if !ok {
		writeHTTPError(w, http.StatusBadRequest, "رمز عبور نامعتبر است", nil)
		return
	}
	key := loginClientKey(r, username)
	if loginThrottled(key) {
		writeHTTPError(w, http.StatusTooManyRequests, "تلاشهای ناموفق زیاد. کمی بعد دوباره تلاش کنید.", map[string]string{"Retry-After": "300"})
		return
	}
	var stored string
	err := db.QueryRow(`SELECT password_hash FROM admin_users WHERE username=?`, username).Scan(&stored)
	valid := err == nil && verifyPassword(password, stored)
	if !valid {
		loginRecordFail(key)
		writeHTTPError(w, http.StatusUnauthorized, "نام کاربری یا رمز عبور اشتباه است", nil)
		return
	}
	if err == nil && isLegacyHash(stored) {
		if newHash, e := hashPassword(password); e == nil {
			_, _ = db.Exec(`UPDATE admin_users SET password_hash=? WHERE username=?`, newHash, username)
		}
	}
	dbWriteMu.Lock()
	token := randomToken(32)
	expires := time.Now().UTC().Add(time.Duration(sessionTTLHrs) * time.Hour).Format(time.RFC3339Nano)
	_, err = db.Exec(`INSERT INTO auth_tokens (token,username,expires_at) VALUES (?,?,?)`, token, username, expires)
	dbWriteMu.Unlock()
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, "خطای داخلی", nil)
		return
	}
	loginClearFails(key)
	w.Header().Set("Cache-Control", "no-store")
	// Secure is mandatory in production (TLS is terminated by Caddy). The
	// COOKIE_SECURE=0 opt-out exists only for a trusted plain-HTTP LAN.
	secure := cookieSecure
	http.SetCookie(w, &http.Cookie{
		Name: "admin_token", Value: token, Path: "/", HttpOnly: true, Secure: secure,
		SameSite: http.SameSiteLaxMode, MaxAge: sessionTTLHrs * 3600,
	})
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "username": username})
}

func adminLogout(w http.ResponseWriter, r *http.Request) {
	if token := getAdminToken(r); token != "" {
		_, _ = db.Exec(`DELETE FROM auth_tokens WHERE token=?`, token)
	}
	http.SetCookie(w, &http.Cookie{Name: "admin_token", Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func adminMe(w http.ResponseWriter, r *http.Request) {
	token := getAdminToken(r)
	if !validateAdminToken(token) {
		writeJSON(w, http.StatusOK, map[string]interface{}{"admin": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"admin": true, "username": adminUsernameForToken(token)})
}

func adminChangePassword(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body == nil {
		writeHTTPError(w, http.StatusBadRequest, "بدنهٔ درخواست نامعتبر است", nil)
		return
	}
	newPW := strings.TrimSpace(asString(body["new_password"], ""))
	if len(newPW) < 12 {
		writeHTTPError(w, http.StatusBadRequest, "رمز عبور باید حداقل ۱۲ کاراکتر باشد", nil)
		return
	}
	token := getAdminToken(r)
	user := adminUsernameForToken(token)
	if user == "" {
		writeHTTPError(w, http.StatusUnauthorized, "Unauthorized", nil)
		return
	}
	hash, err := hashPassword(newPW)
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, "خطای داخلی", nil)
		return
	}
	_, _ = db.Exec(`UPDATE admin_users SET password_hash=? WHERE username=?`, hash, user)
	_, _ = db.Exec(`DELETE FROM auth_tokens WHERE username=? AND token<>?`, user, token)
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

// ── Settings ────────────────────────────────────────────────────────

func settingsGet(w http.ResponseWriter, r *http.Request) {
	token := getAdminToken(r)
	isAdmin := validateAdminToken(token)
	data := allSettings()
	reg := providersFromSettings(data)
	chosen := defaultIfEmpty(data["or_provider"], "openrouter")
	chatReady := false
	if chosen == "roundrobin" {
		for _, n := range providerOrder {
			if reg[n].Key != "" {
				chatReady = true
			}
		}
	} else {
		chatReady = reg[chosen].Key != ""
	}
	result := map[string]interface{}{
		"model": data["or_model"], "stream": data["or_stream"], "websearch": data["or_websearch"],
		"ws_show_ui": data["ws_show_ui"], "ws_provider": data["ws_provider"], "or_provider": data["or_provider"],
		"brave_count": data["brave_count"], "serper_count": data["serper_count"], "keenable_count": data["keenable_count"],
		"apikey_set": chatReady,
		"nine_key_set": reg["9router"].Key != "", "agent_key_set": reg["agentrouter"].Key != "",
		"af_key_set": reg["airforce"].Key != "", "amd_key_set": reg["amd"].Key != "",
		"brave_key_set": data["brave_apikey"] != "", "serper_key_set": data["serper_apikey"] != "", "keenable_key_set": data["keenable_apikey"] != "",
	}
	if isAdmin {
		for _, k := range []string{"apikey", "nine_apikey", "agent_apikey", "af_apikey", "amd_apikey", "amd_base", "brave_apikey", "serper_apikey", "keenable_apikey"} {
			key := k
			if k == "apikey" {
				key = "or_apikey"
			}
			result[k] = data[key]
		}
		result["sysprompt"] = data["or_sysprompt"]
		for _, role := range []string{"logical", "creative", "risk"} {
			result["biz_"+role+"_provider"] = data["biz_"+role+"_provider"]
			result["biz_"+role+"_model"] = data["biz_"+role+"_model"]
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, result)
}

var settingsMapping = map[string]string{
	"apikey": "or_apikey", "nine_apikey": "nine_apikey", "agent_apikey": "agent_apikey",
	"af_apikey": "af_apikey", "af_base": "af_base", "amd_apikey": "amd_apikey", "amd_base": "amd_base",
	"or_provider": "or_provider", "nine_base": "nine_base", "agent_base": "agent_base",
	"model": "or_model", "stream": "or_stream", "sysprompt": "or_sysprompt", "websearch": "or_websearch",
	"ws_show_ui": "ws_show_ui", "ws_provider": "ws_provider", "brave_apikey": "brave_apikey",
	"brave_count": "brave_count", "serper_apikey": "serper_apikey", "serper_count": "serper_count",
	"keenable_apikey": "keenable_apikey", "keenable_count": "keenable_count",
	"biz_logical_provider": "biz_logical_provider", "biz_logical_model": "biz_logical_model",
	"biz_creative_provider": "biz_creative_provider", "biz_creative_model": "biz_creative_model",
	"biz_risk_provider": "biz_risk_provider", "biz_risk_model": "biz_risk_model",
}

var reBizModel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._\-/:]+$`)

func settingsPost(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		body = map[string]interface{}{}
	}
	now := nowISO()
	for field, key := range settingsMapping {
		raw, ok := body[field]
		if !ok {
			continue
		}
		value := asString(raw, "")
		if strings.HasPrefix(key, "biz_") {
			if strings.HasSuffix(key, "_provider") {
				if !inProviderOrder(value) {
					continue
				}
			} else if len(value) > 128 || (value != "" && !reBizModel.MatchString(value)) {
				continue
			}
		}
		if strings.HasSuffix(key, "_apikey") && len(value) > 512 {
			continue
		}
		if key == "or_provider" && !inProviderOrder(value) && value != "roundrobin" {
			continue
		}
		if key == "ws_provider" && !map[string]bool{"openrouter": true, "brave": true, "serper": true, "keenable": true}[value] {
			continue
		}
		if strings.HasSuffix(key, "_base") && !validBaseURL(value) {
			continue
		}
		if strings.HasSuffix(key, "_model") && len(value) > 256 {
			continue
		}
		if strings.HasSuffix(key, "_count") || strings.HasSuffix(key, "_quota") || strings.HasSuffix(key, "_agents") || strings.HasSuffix(key, "_rounds") {
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > 1000 {
				continue
			}
		}
		_, _ = db.Exec(`INSERT INTO settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, key, value, now)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

// ── Admin model registry ─────────────────────────────────────────────

func adminListModels(w http.ResponseWriter, r *http.Request) {
	provider := strings.TrimSpace(r.URL.Query().Get("provider"))
	models := []interface{}{}
	for _, m := range listModels(provider, false) {
		models = append(models, modelJSON(m))
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"models": models, "providers": configuredProviders(providerRegistry()), "all_providers": providerOrder,
	})
}

func adminCreateModel(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		body = map[string]interface{}{}
	}
	provider := strings.TrimSpace(asString(body["provider"], ""))
	modelID := strings.TrimSpace(asString(body["model_id"], ""))
	display := strings.TrimSpace(asString(body["display_name"], ""))
	if display == "" {
		display = modelID
	}
	if !inProviderOrder(provider) {
		writeHTTPError(w, http.StatusBadRequest, "پروایدر نامعتبر است", nil)
		return
	}
	if modelID == "" {
		writeHTTPError(w, http.StatusBadRequest, "model_id الزامی است", nil)
		return
	}
	short := truncate(strings.TrimSpace(asString(body["short_label"], "")), 16)
	enabled := 1
	if v, ok := body["enabled"]; ok && !asBool(v, true) {
		enabled = 0
	}
	rtEnabled := 1
	if v, ok := body["roundtable_enabled"]; ok && !asBool(v, true) {
		rtEnabled = 0
	}
	modEnabled := 1
	if v, ok := body["moderator_enabled"]; ok && !asBool(v, true) {
		modEnabled = 0
	}
	priority := asInt(body["priority"], 100)
	res, err := db.Exec(`INSERT INTO rt_models (provider,model_id,display_name,short_label,enabled,roundtable_enabled,moderator_enabled,priority,created_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		provider, modelID, display, short, enabled, rtEnabled, modEnabled, priority, nowISO())
	if err != nil {
		writeHTTPError(w, http.StatusConflict, "این مدل برای این پروایدر قبلاً ثبت شده است", nil)
		return
	}
	id, _ := res.LastInsertId()
	var row dbModel
	var e, r2, m2 int
	err = db.QueryRow(`SELECT id,provider,model_id,display_name,short_label,enabled,roundtable_enabled,moderator_enabled,priority FROM rt_models WHERE id=?`, id).
		Scan(&row.ID, &row.Provider, &row.ModelID, &row.DisplayName, &row.ShortLabel, &e, &r2, &m2, &row.Priority)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"id": id, "provider": provider, "model_id": modelID, "display_name": display, "short_label": short, "enabled": enabled == 1, "roundtable_enabled": rtEnabled == 1, "moderator_enabled": modEnabled == 1, "priority": priority})
		return
	}
	row.Enabled = e != 0
	row.RoundtableEnabled = r2 != 0
	row.ModeratorEnabled = m2 != 0
	writeJSON(w, http.StatusOK, modelJSON(row))
}

func adminUpdateModel(w http.ResponseWriter, r *http.Request, mid int) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		body = map[string]interface{}{}
	}
	sets := []string{}
	args := []interface{}{}
	if v, ok := body["display_name"]; ok {
		sets = append(sets, "display_name=?")
		args = append(args, strings.TrimSpace(asString(v, "")))
	}
	if v, ok := body["short_label"]; ok {
		sets = append(sets, "short_label=?")
		args = append(args, truncate(strings.TrimSpace(asString(v, "")), 16))
	}
	if v, ok := body["model_id"]; ok {
		sets = append(sets, "model_id=?")
		args = append(args, strings.TrimSpace(asString(v, "")))
	}
	for _, k := range []string{"enabled", "roundtable_enabled", "moderator_enabled"} {
		if v, ok := body[k]; ok {
			sets = append(sets, k+"=?")
			if asBool(v, false) {
				args = append(args, 1)
			} else {
				args = append(args, 0)
			}
		}
	}
	if v, ok := body["priority"]; ok {
		sets = append(sets, "priority=?")
		args = append(args, asInt(v, 100))
	}
	if len(sets) == 0 {
		writeHTTPError(w, http.StatusBadRequest, "فیلدی برای بروزرسانی ارسال نشد", nil)
		return
	}
	args = append(args, mid)
	res, err := db.Exec(`UPDATE rt_models SET `+strings.Join(sets, ",")+` WHERE id=?`, args...)
	if err != nil || rowsAffected(res) == 0 {
		writeHTTPError(w, http.StatusNotFound, "مدل یافت نشد", nil)
		return
	}
	var row dbModel
	var e, r2, m2 int
	err = db.QueryRow(`SELECT id,provider,model_id,display_name,short_label,enabled,roundtable_enabled,moderator_enabled,priority FROM rt_models WHERE id=?`, mid).
		Scan(&row.ID, &row.Provider, &row.ModelID, &row.DisplayName, &row.ShortLabel, &e, &r2, &m2, &row.Priority)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound, "مدل یافت نشد", nil)
		return
	}
	row.Enabled = e != 0
	row.RoundtableEnabled = r2 != 0
	row.ModeratorEnabled = m2 != 0
	writeJSON(w, http.StatusOK, modelJSON(row))
}

func rowsAffected(res interface{ RowsAffected() (int64, error) }) int64 {
	n, _ := res.RowsAffected()
	return n
}

func adminDeleteModel(w http.ResponseWriter, r *http.Request, mid int) {
	res, err := db.Exec(`DELETE FROM rt_models WHERE id=?`, mid)
	if err != nil || rowsAffected(res) == 0 {
		writeHTTPError(w, http.StatusNotFound, "مدل یافت نشد", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

// ── Buttons ─────────────────────────────────────────────────────────

func buttonsGet(w http.ResponseWriter, r *http.Request) {
	rows, err := db.Query(`SELECT id,label,prompt,emoji FROM custom_buttons ORDER BY id ASC`)
	out := []interface{}{}
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var id int
			var label, prompt, emoji string
			if rows.Scan(&id, &label, &prompt, &emoji) == nil {
				out = append(out, map[string]interface{}{"id": id, "label": label, "prompt": prompt, "emoji": emoji})
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func buttonsPost(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body == nil {
		writeHTTPError(w, http.StatusBadRequest, "بدنهٔ درخواست نامعتبر است", nil)
		return
	}
	label := strings.TrimSpace(asString(body["label"], ""))
	prompt := strings.TrimSpace(asString(body["prompt"], ""))
	emoji := truncate(strings.TrimSpace(defaultIfEmpty(asString(body["emoji"], ""), "💬")), 8)
	if label == "" || prompt == "" {
		writeHTTPError(w, http.StatusBadRequest, "label and prompt required", nil)
		return
	}
	if len(label) > 120 || len(prompt) > 4000 {
		writeHTTPError(w, http.StatusBadRequest, "label یا prompt بیش از حد طولانی است", nil)
		return
	}
	_, _ = db.Exec(`INSERT INTO custom_buttons (label,prompt,emoji,created_at) VALUES (?,?,?,?)`, label, prompt, emoji, nowISO())
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func buttonsDelete(w http.ResponseWriter, r *http.Request, id int) {
	_, _ = db.Exec(`DELETE FROM custom_buttons WHERE id=?`, id)
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

// ── Sessions ────────────────────────────────────────────────────────

func sessionsList(w http.ResponseWriter, r *http.Request) {
	vid := getVisitorID(r)
	setVisitorCookie(w, vid)
	rows, err := db.Query(`SELECT id,title,model,created_at,updated_at FROM sessions WHERE visitor_id=? ORDER BY updated_at DESC LIMIT 100`, vid)
	out := []interface{}{}
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var id, title, model, created, updated string
			if rows.Scan(&id, &title, &model, &created, &updated) == nil {
				out = append(out, map[string]interface{}{"id": id, "title": title, "model": model, "created_at": created, "updated_at": updated})
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func sessionsCreate(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body == nil {
		body = map[string]interface{}{}
	}
	vid := getVisitorID(r)
	setVisitorCookie(w, vid)
	sid := newUUID()
	now := nowISO()
	title := truncate(defaultIfEmpty(asString(body["title"], ""), "گفتگوی جدید"), 200)
	model := truncate(asString(body["model"], ""), 128)
	if _, err := db.ExecContext(r.Context(), `INSERT INTO sessions (id,visitor_id,title,model,created_at,updated_at) VALUES (?,?,?,?,?,?)`, sid, vid, title, model, now, now); err != nil {
		writeHTTPError(w, http.StatusInternalServerError, "ایجاد گفتگو انجام نشد.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"id": sid, "title": title, "model": model, "created_at": now, "updated_at": now})
}

func sessionOwned(sid, vid string) bool {
	var id string
	return db.QueryRow(`SELECT id FROM sessions WHERE id=? AND visitor_id=?`, sid, vid).Scan(&id) == nil
}

func sessionsUpdate(w http.ResponseWriter, r *http.Request, sid string) {
	vid := getVisitorID(r)
	setVisitorCookie(w, vid)
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body == nil {
		body = map[string]interface{}{}
	}
	if !sessionOwned(sid, vid) {
		writeHTTPError(w, http.StatusForbidden, "Forbidden", nil)
		return
	}
	now := nowISO()
	if v, ok := body["title"]; ok {
		_, _ = db.Exec(`UPDATE sessions SET title=?,updated_at=? WHERE id=?`, truncate(asString(v, ""), 200), now, sid)
	}
	if v, ok := body["model"]; ok {
		_, _ = db.Exec(`UPDATE sessions SET model=?,updated_at=? WHERE id=?`, truncate(asString(v, ""), 128), now, sid)
	} else {
		_, _ = db.Exec(`UPDATE sessions SET updated_at=? WHERE id=?`, now, sid)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func sessionsDelete(w http.ResponseWriter, r *http.Request, sid string) {
	vid := getVisitorID(r)
	setVisitorCookie(w, vid)
	if _, err := db.ExecContext(r.Context(), `DELETE FROM sessions WHERE id=? AND visitor_id=?`, sid, vid); err != nil {
		writeHTTPError(w, http.StatusInternalServerError, "حذف گفتگو انجام نشد.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func messagesGet(w http.ResponseWriter, r *http.Request, sid string) {
	vid := getVisitorID(r)
	setVisitorCookie(w, vid)
	if !sessionOwned(sid, vid) {
		writeHTTPError(w, http.StatusForbidden, "Forbidden", nil)
		return
	}
	rows, err := db.QueryContext(r.Context(), `SELECT role,content FROM messages WHERE session_id=? ORDER BY id ASC`, sid)
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, "خواندن پیام‌ها انجام نشد.", nil)
		return
	}
	defer rows.Close()
	type message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	out := []message{}
	for rows.Next() {
		var m message
		if err := rows.Scan(&m.Role, &m.Content); err != nil {
			writeHTTPError(w, http.StatusInternalServerError, "خواندن پیام‌ها انجام نشد.", nil)
			return
		}
		out = append(out, m)
	}
	if rows.Err() != nil {
		writeHTTPError(w, http.StatusInternalServerError, "خواندن پیام‌ها انجام نشد.", nil)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func messagesPost(w http.ResponseWriter, r *http.Request, sid string) {
	vid := getVisitorID(r)
	setVisitorCookie(w, vid)
	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body == nil {
		writeHTTPError(w, http.StatusBadRequest, "بدنهٔ درخواست نامعتبر است", nil)
		return
	}
	role := asString(body["role"], "")
	content, ok := body["content"].(string)
	if role != "user" && role != "assistant" {
		writeHTTPError(w, http.StatusBadRequest, "نقش نامعتبر است", nil)
		return
	}
	if !ok || strings.TrimSpace(content) == "" {
		writeHTTPError(w, http.StatusBadRequest, "متن پیام نامعتبر است", nil)
		return
	}
	if len(content) > maxMessageChars && utf8.RuneCountInString(content) > maxMessageChars {
		writeHTTPError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("متن پیام نباید بیش از %d کاراکتر باشد.", maxMessageChars), nil)
		return
	}
	// Claim the owned session and persist its metadata and message atomically.
	ctx := r.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, "ذخیرهٔ پیام انجام نشد.", nil)
		return
	}
	defer tx.Rollback()
	now := nowISO()
	var model *string
	if name, ok := body["model"].(string); ok && role == "user" {
		name = truncate(name, 128)
		model = &name
	}
	result, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at=?, model=COALESCE(?,model) WHERE id=? AND visitor_id=?`, now, model, sid, vid)
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, "ذخیرهٔ پیام انجام نشد.", nil)
		return
	}
	count, err := result.RowsAffected()
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, "ذخیرهٔ پیام انجام نشد.", nil)
		return
	}
	if count == 0 {
		writeHTTPError(w, http.StatusForbidden, "Forbidden", nil)
		return
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO messages (session_id,role,content,created_at) VALUES (?,?,?,?)`, sid, role, content, now); err != nil || tx.Commit() != nil {
		writeHTTPError(w, http.StatusInternalServerError, "ذخیرهٔ پیام انجام نشد.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

// ── RT session listing/detail ───────────────────────────────────────

func rtSessionsList(w http.ResponseWriter, r *http.Request) {
	vid := getVisitorID(r)
	setVisitorCookie(w, vid)
	rows, err := db.Query(`SELECT id,question,mode,rounds,status,consensus,confidence,created_at FROM roundtable_sessions WHERE visitor_id=? ORDER BY created_at DESC LIMIT 50`, vid)
	out := []interface{}{}
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var id, question, mode, status, created string
			var rounds int
			var consensus, confidence interface{}
			if rows.Scan(&id, &question, &mode, &rounds, &status, &consensus, &confidence, &created) == nil {
				out = append(out, map[string]interface{}{"id": id, "question": question, "mode": mode, "rounds": rounds, "status": status, "consensus": consensus, "confidence": confidence, "created_at": created})
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func rtSessionDetail(w http.ResponseWriter, r *http.Request, rid string) {
	vid := getVisitorID(r)
	setVisitorCookie(w, vid)
	var id, question, mode, status, created, updated string
	var rounds int
	var consensus, confidence interface{}
	var finalAnswer interface{}
	err := db.QueryRow(`SELECT id,visitor_id,question,mode,rounds,status,consensus,confidence,final_answer,created_at,updated_at FROM roundtable_sessions WHERE id=? AND visitor_id=?`, rid, vid).
		Scan(&id, new(string), &question, &mode, &rounds, &status, &consensus, &confidence, &finalAnswer, &created, &updated)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound, "Not found", nil)
		return
	}
	session := map[string]interface{}{
		"id": id, "question": question, "visitor_id": vid, "mode": mode, "rounds": rounds, "status": status,
		"consensus": consensus, "confidence": confidence, "final_answer": finalAnswer,
		"created_at": created, "updated_at": updated,
	}
	agents := []interface{}{}
	rows, _ := db.Query(`SELECT id,session_id,slot,provider,model_id,role,status FROM roundtable_agents WHERE session_id=? ORDER BY slot`, rid)
	if rows != nil {
		for rows.Next() {
			var aid int64
			var sid, provider, modelID, role, status string
			var slot int
			if rows.Scan(&aid, &sid, &slot, &provider, &modelID, &role, &status) == nil {
				agents = append(agents, map[string]interface{}{"id": aid, "session_id": sid, "slot": slot, "provider": provider, "model_id": modelID, "role": role, "status": status})
			}
		}
		rows.Close()
	}
	responses := []interface{}{}
	rows, _ = db.Query(`SELECT id,session_id,agent_id,round,content_json,confidence,created_at FROM agent_responses WHERE session_id=? ORDER BY round,id`, rid)
	if rows != nil {
		for rows.Next() {
			var rid2 int64
			var sid, contentJSON, createdAt string
			var agentID, round int
			var conf interface{}
			if rows.Scan(&rid2, &sid, &agentID, &round, &contentJSON, &conf, &createdAt) == nil {
				obj := ensureRTObj(rtJSON(contentJSON), fmt.Sprint(agentID), round)
				responses = append(responses, map[string]interface{}{
					"id": rid2, "session_id": sid, "agent_id": agentID, "round": round,
					"content_json": contentJSON, "confidence": conf, "created_at": createdAt, "content": obj,
				})
			}
		}
		rows.Close()
	}
	moderator := map[string]interface{}{}
	var modJSON string
	if db.QueryRow(`SELECT content_json FROM moderator_results WHERE session_id=? ORDER BY id DESC LIMIT 1`, rid).Scan(&modJSON) == nil {
		moderator = ensureRTObj(rtJSON(modJSON), "mod", 4)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"session": session, "agents": agents, "responses": responses, "moderator": moderator})
}

// ── Dashboard ────────────────────────────────────────────────────────

func dashboardHandler(w http.ResponseWriter, r *http.Request) {
	days := asInt(r.URL.Query().Get("days"), 7)
	if days != 1 && days != 7 && days != 30 {
		writeHTTPError(w, http.StatusUnprocessableEntity, "days must be 1, 7 or 30", map[string]string{"Cache-Control": "no-store"})
		return
	}
	end := time.Now().UTC()
	start := end.AddDate(0, 0, -days)
	startS, endS := start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano)
	summary := map[string]interface{}{}
	var requests, errors, cancelled, usageReported int
	var avgLatency float64
	err := db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(outcome='error'),0), COALESCE(SUM(outcome='cancelled'),0), AVG(duration_ms),
		COALESCE(SUM(CAST(prompt_tokens AS REAL)),0), COALESCE(SUM(CAST(completion_tokens AS REAL)),0),
		COALESCE(SUM(CAST(total_tokens AS REAL)),0),
		COALESCE(SUM(prompt_tokens IS NOT NULL OR completion_tokens IS NOT NULL OR total_tokens IS NOT NULL),0)
		FROM api_metrics WHERE created_at >= ? AND created_at <= ?`, startS, endS).
		Scan(&requests, &errors, &cancelled, &avgLatency,
			new(float64), new(float64), new(float64), &usageReported)
	if err != nil {
		writeHTTPError(w, http.StatusServiceUnavailable, "Dashboard temporarily unavailable", map[string]string{"Cache-Control": "no-store"})
		return
	}
	var pt, ct, tt float64
	_ = db.QueryRow(`SELECT COALESCE(SUM(CAST(prompt_tokens AS REAL)),0), COALESCE(SUM(CAST(completion_tokens AS REAL)),0), COALESCE(SUM(CAST(total_tokens AS REAL)),0) FROM api_metrics WHERE created_at >= ? AND created_at <= ?`, startS, endS).Scan(&pt, &ct, &tt)
	errorRate := 0.0
	if requests > 0 {
		errorRate = 100.0 * float64(errors) / float64(requests)
	}
	summary = map[string]interface{}{
		"requests": requests, "errors": errors, "cancelled": cancelled, "avg_latency_ms": avgLatency,
		"prompt_tokens": int64(pt), "completion_tokens": int64(ct), "total_tokens": int64(tt),
		"usage_reported": usageReported, "usage_missing": requests - usageReported, "error_rate": errorRate,
	}
	fmtStr := "%Y-%m-%dT00:00:00+00:00"
	if days == 1 {
		fmtStr = "%Y-%m-%dT%H:00:00+00:00"
	}
	series := []interface{}{}
	rows, _ := db.Query(`SELECT strftime(?,created_at) AS bucket, COUNT(*) AS requests, SUM(outcome='error') AS errors,
		COALESCE(SUM(CAST(total_tokens AS REAL)),0) AS total_tokens, AVG(duration_ms) AS avg_latency_ms
		FROM api_metrics WHERE created_at >= ? AND created_at <= ? GROUP BY bucket ORDER BY bucket`, fmtStr, startS, endS)
	if rows != nil {
		for rows.Next() {
			var bucket string
			var reqs, errs int
			var tokens float64
			var lat interface{}
			if rows.Scan(&bucket, &reqs, &errs, &tokens, &lat) == nil {
				series = append(series, map[string]interface{}{"bucket": bucket, "requests": reqs, "errors": errs, "total_tokens": int64(tokens), "avg_latency_ms": lat})
			}
		}
		rows.Close()
	}
	breakdown := []interface{}{}
	rows, _ = db.Query(`SELECT error_code AS code, COUNT(*) AS count FROM api_metrics WHERE outcome='error' AND created_at >= ? AND created_at <= ? GROUP BY error_code ORDER BY count DESC, code LIMIT 30`, startS, endS)
	if rows != nil {
		for rows.Next() {
			var code string
			var count int
			if rows.Scan(&code, &count) == nil {
				breakdown = append(breakdown, map[string]interface{}{"code": code, "count": count})
			}
		}
		rows.Close()
	}
	recentErrors := []interface{}{}
	rows, _ = db.Query(`SELECT created_at,source,provider,model,status,error_code AS code FROM api_metrics WHERE outcome='error' AND created_at >= ? AND created_at <= ? ORDER BY created_at DESC,id DESC LIMIT 30`, startS, endS)
	if rows != nil {
		for rows.Next() {
			var created, source, provider, model, code string
			var status interface{}
			if rows.Scan(&created, &source, &provider, &model, &status, &code) == nil {
				recentErrors = append(recentErrors, map[string]interface{}{"created_at": created, "source": source, "provider": provider, "model": model, "status": status, "code": code})
			}
		}
		rows.Close()
	}
	providers := []interface{}{}
	rows, _ = db.Query(`SELECT provider,COUNT(*) AS requests,SUM(outcome='error') AS errors, COALESCE(SUM(CAST(total_tokens AS REAL)),0) AS total_tokens FROM api_metrics WHERE created_at >= ? AND created_at <= ? GROUP BY provider ORDER BY requests DESC,provider LIMIT 30`, startS, endS)
	if rows != nil {
		for rows.Next() {
			var provider string
			var reqs, errs int
			var tokens float64
			if rows.Scan(&provider, &reqs, &errs, &tokens) == nil {
				providers = append(providers, map[string]interface{}{"provider": provider, "requests": reqs, "errors": errs, "total_tokens": int64(tokens)})
			}
		}
		rows.Close()
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"days": days, "generated_at": end.Format(time.RFC3339Nano),
		"summary": summary, "series": series, "error_breakdown": breakdown,
		"recent_errors": recentErrors, "providers": providers,
		"security": map[string]interface{}{"telemetry_redacted": true, "retention_days": 30, "admin_only": true},
	})
}

// readFileSelf is defined in main.go (reads relative to the executable / working dir).
var _ = io.EOF
