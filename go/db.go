package main

import (
	"database/sql"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// db is a single shared *sql.DB since modernc.org/sqlite is concurrency-safe.
var db *sql.DB

var (
	dbWriteMu sync.Mutex // serialises reserved quota / login token writes

	metricCleanupMu     sync.Mutex
	metricCleanupNextAt time.Time
)

func openDB() error {
	ensureDBDir()
	conn, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(10000)&_pragma=cache_size(-16000)&_pragma=temp_store(MEMORY)")
	if err != nil {
		return err
	}
	conn.SetMaxOpenConns(8)
	conn.SetMaxIdleConns(4)
	db = conn
	return initSchema()
}

func execs(statements ...string) {
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			// An ALTER TABLE adding a column that already exists is harmless.
			if strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
				continue
			}
			log.Printf("schema init: %v — %s", err, stmt[:min(len(stmt), 80)])
		}
	}
}

func initSchema() error {
	execs(
		`CREATE TABLE IF NOT EXISTS api_metrics (
			id INTEGER PRIMARY KEY AUTOINCREMENT, created_at TEXT NOT NULL,
			source TEXT NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL,
			outcome TEXT NOT NULL CHECK(outcome IN ('success','error','cancelled')),
			status INTEGER, error_code TEXT NOT NULL, duration_ms REAL NOT NULL,
			prompt_tokens INTEGER, completion_tokens INTEGER, total_tokens INTEGER)`,
		`CREATE INDEX IF NOT EXISTS idx_api_metrics_created ON api_metrics(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_api_metrics_errors ON api_metrics(outcome, created_at)`,
		`DELETE FROM api_metrics WHERE created_at < '`+cutoff30()+`'`,
		`CREATE TABLE IF NOT EXISTS admin_users (
			id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT UNIQUE NOT NULL,
			password_hash TEXT NOT NULL, created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS auth_tokens (
			token TEXT PRIMARY KEY, username TEXT NOT NULL, expires_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY, visitor_id TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT 'گفتگوی جدید', model TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
		`ALTER TABLE sessions ADD COLUMN visitor_id TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL,
			role TEXT NOT NULL, content TEXT NOT NULL, created_at TEXT NOT NULL,
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_visitor ON sessions(visitor_id)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id, id)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_visitor_updated ON sessions(visitor_id, updated_at DESC)`,
		`CREATE TABLE IF NOT EXISTS custom_buttons (
			id INTEGER PRIMARY KEY AUTOINCREMENT, label TEXT NOT NULL,
			prompt TEXT NOT NULL, emoji TEXT NOT NULL DEFAULT '💬',
			created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS business_profiles (
			visitor_id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '',
			business_model TEXT NOT NULL DEFAULT '', customer TEXT NOT NULL DEFAULT '',
			offer TEXT NOT NULL DEFAULT '', sales TEXT NOT NULL DEFAULT '',
			marketing TEXT NOT NULL DEFAULT '', budget TEXT NOT NULL DEFAULT '',
			goals TEXT NOT NULL DEFAULT '', constraints TEXT NOT NULL DEFAULT '',
			step INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS business_consultations (
			id INTEGER PRIMARY KEY AUTOINCREMENT, visitor_id TEXT NOT NULL,
			question TEXT NOT NULL, final_answer TEXT NOT NULL,
			created_at TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS idx_biz_consult_visitor ON business_consultations(visitor_id, id)`,
		`CREATE TABLE IF NOT EXISTS roundtable_sessions (
			id TEXT PRIMARY KEY, visitor_id TEXT NOT NULL,
			question TEXT NOT NULL, mode TEXT NOT NULL,
			rounds INTEGER NOT NULL, status TEXT NOT NULL,
			consensus REAL, confidence REAL, final_answer TEXT,
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS roundtable_agents (
			id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL,
			slot INTEGER NOT NULL, provider TEXT NOT NULL,
			model_id TEXT NOT NULL, role TEXT NOT NULL, status TEXT NOT NULL,
			FOREIGN KEY(session_id) REFERENCES roundtable_sessions(id) ON DELETE CASCADE)`,
		`CREATE TABLE IF NOT EXISTS agent_responses (
			id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL,
			agent_id INTEGER NOT NULL, round INTEGER NOT NULL,
			content_json TEXT NOT NULL, confidence REAL, created_at TEXT NOT NULL,
			FOREIGN KEY(session_id) REFERENCES roundtable_sessions(id) ON DELETE CASCADE,
			FOREIGN KEY(agent_id) REFERENCES roundtable_agents(id) ON DELETE CASCADE)`,
		`CREATE TABLE IF NOT EXISTS moderator_results (
			id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL,
			content_json TEXT NOT NULL, created_at TEXT NOT NULL,
			FOREIGN KEY(session_id) REFERENCES roundtable_sessions(id) ON DELETE CASCADE)`,
		`CREATE INDEX IF NOT EXISTS idx_rt_sessions_visitor ON roundtable_sessions(visitor_id)`,
		`CREATE INDEX IF NOT EXISTS idx_rt_agents_session ON roundtable_agents(session_id, slot)`,
		`CREATE INDEX IF NOT EXISTS idx_mod_results_session ON moderator_results(session_id, id)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_responses_session ON agent_responses(session_id, id)`,
		`CREATE INDEX IF NOT EXISTS idx_rt_sessions_created ON roundtable_sessions(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_auth_tokens_expires ON auth_tokens(expires_at)`,
		`CREATE TABLE IF NOT EXISTS rt_models (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			provider TEXT NOT NULL,
			model_id TEXT NOT NULL,
			display_name TEXT NOT NULL,
			short_label TEXT NOT NULL DEFAULT '',
			enabled INTEGER NOT NULL DEFAULT 1,
			roundtable_enabled INTEGER NOT NULL DEFAULT 1,
			moderator_enabled INTEGER NOT NULL DEFAULT 1,
			priority INTEGER NOT NULL DEFAULT 100,
			created_at TEXT NOT NULL,
			UNIQUE(provider, model_id))`,
		`CREATE INDEX IF NOT EXISTS idx_rt_models_provider ON rt_models(provider, enabled)`,
		`CREATE INDEX IF NOT EXISTS idx_agent_responses_round ON agent_responses(session_id, round)`,
	)
	// Bootstrap admin only when an actual password was supplied.
	if adminPassword != "" {
		hash, err := hashPassword(adminPassword)
		if err != nil {
			return fmt.Errorf("hashing admin password: %w", err)
		}
		if _, err := db.Exec(
			`INSERT OR IGNORE INTO admin_users (username,password_hash,created_at) VALUES (?,?,?)`,
			adminUsername, hash, nowISO()); err != nil {
			return err
		}
	} else {
		log.Print("ADMIN_PASSWORD is not set — no admin account was created.")
	}
	now := nowISO()
	for k, v := range defaultSettings {
		if _, err := db.Exec(`INSERT OR IGNORE INTO settings (key,value,updated_at) VALUES (?,?,?)`, k, v, now); err != nil {
			return err
		}
	}
	return nil
}

func cutoff30() string {
	return time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339Nano)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

var defaultSettings = map[string]string{
	"or_apikey":       "",
	"or_provider":     "openrouter",
	"nine_apikey":     "",
	"nine_base":       "https://9router.com/api/v1",
	"agent_apikey":    "",
	"agent_base":      "https://agentrouter.org/api/v1",
	"af_apikey":       "",
	"af_base":         "https://api.airforce/v1",
	"amd_apikey":      "",
	"amd_base":        "https://developer.amd.com.cn/radeon/api/v1",
	"or_model":        "anthropic/claude-opus-4",
	"or_stream":       "true",
	"or_sysprompt":    "You are Claude, an AI assistant made by Anthropic. You respond concisely and directly, only using emojis if explicitly requested. Your responses should be short and tight - no unnecessary fluff. Use markdown formatting for readability. When referencing files, include the path with optional line numbers as clickable links. For code, default to no comments unless the WHY is non-obvious. Keep responses brief and actionable.",
	"or_websearch":    "false",
	"ws_show_ui":      "true",
	"ws_provider":     "openrouter",
	"brave_apikey":    "",
	"brave_count":     "5",
	"serper_apikey":   "",
	"serper_count":    "5",
	"keenable_apikey": "",
	"keenable_count":  "5",
	"rt_enabled":      "true",
	"rt_min_agents":   "2",
	"rt_max_agents":   "4",
	"rt_default_rounds": "3",
	"rt_timeout":      "60",
	"rt_daily_quota":  "50",
	"rt_moderator_model": "",
	"rt_moderator_provider": "",
	"biz_logical_provider": "openrouter",
	"biz_logical_model": "anthropic/claude-opus-4",
	"biz_creative_provider": "openrouter",
	"biz_creative_model": "anthropic/claude-opus-4",
	"biz_risk_provider": "openrouter",
	"biz_risk_model": "anthropic/claude-opus-4",
}

func getSetting(key, def string) string {
	var v string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v); err != nil {
		return def
	}
	return v
}

func allSettings() map[string]string {
	out := map[string]string{}
	rows, err := db.Query(`SELECT key,value FROM settings`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) == nil {
			out[k] = v
		}
	}
	return out
}

type provider struct {
	Base string
	Key  string
	Name string
}

func providerRegistry() map[string]provider {
	return providersFromSettings(allSettings())
}

func providersFromSettings(settings map[string]string) map[string]provider {
	return map[string]provider{
		"openrouter": {Base: apiBase, Key: strings.TrimSpace(settings["or_apikey"]), Name: "openrouter"},
		"9router":    {Base: defaultIfEmpty(strings.TrimSpace(settings["nine_base"]), "https://9router.com/api/v1"), Key: strings.TrimSpace(settings["nine_apikey"]), Name: "9router"},
		"agentrouter": {Base: defaultIfEmpty(strings.TrimSpace(settings["agent_base"]), "https://agentrouter.org/api/v1"), Key: strings.TrimSpace(settings["agent_apikey"]), Name: "agentrouter"},
		"airforce":   {Base: defaultIfEmpty(strings.TrimSpace(settings["af_base"]), "https://api.airforce/v1"), Key: strings.TrimSpace(settings["af_apikey"]), Name: "airforce"},
		"amd":        {Base: defaultIfEmpty(strings.TrimSpace(settings["amd_base"]), "https://developer.amd.com.cn/radeon/api/v1"), Key: strings.TrimSpace(settings["amd_apikey"]), Name: "amd"},
	}
}

func defaultIfEmpty(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func configuredProviders(reg map[string]provider) []string {
	out := []string{}
	for _, n := range providerOrder {
		if reg[n].Key != "" {
			out = append(out, n)
		}
	}
	return out
}

func resolveProvider(reg map[string]provider, name string) (base, key, canonical string, err error) {
	p, ok := reg[name]
	if !ok {
		return "", "", "", fmt.Errorf("پروایدر ناشناخته: %s", name)
	}
	if p.Key == "" {
		return "", "", "", fmt.Errorf("کلید API برای %s تنظیم نشده است.", name)
	}
	return p.Base, p.Key, p.Name, nil
}

type modelRow struct {
	ID                int64  `json:"id"`
	Provider          string `json:"provider"`
	ModelID           string `json:"model_id"`
	DisplayName       string `json:"display_name"`
	ShortLabel        string `json:"short_label"`
	Enabled           bool   `json:"enabled"`
	RoundtableEnabled bool   `json:"roundtable_enabled"`
	ModeratorEnabled  bool   `json:"moderator_enabled"`
	Priority          int    `json:"priority"`
	Live              bool   `json:"live,omitempty"`
}

type dbModel struct {
	ID                int64
	Provider          string
	ModelID           string
	DisplayName       string
	ShortLabel        string
	Enabled           bool
	RoundtableEnabled bool
	ModeratorEnabled  bool
	Priority          int
}

func scanModel(rows *sql.Rows) (dbModel, error) {
	var m dbModel
	var shortLabel string
	var enabled, rtEnabled, modEnabled int
	err := rows.Scan(&m.ID, &m.Provider, &m.ModelID, &m.DisplayName, &shortLabel,
		&enabled, &rtEnabled, &modEnabled, &m.Priority)
	m.ShortLabel = shortLabel
	m.Enabled = enabled != 0
	m.RoundtableEnabled = rtEnabled != 0
	m.ModeratorEnabled = modEnabled != 0
	return m, err
}

func modelJSON(m dbModel) map[string]interface{} {
	label := m.ShortLabel
	if label == "" {
		label = truncate(m.DisplayName, 14)
	}
	return map[string]interface{}{
		"id": m.ID, "provider": m.Provider, "model_id": m.ModelID,
		"display_name": m.DisplayName, "short_label": label,
		"enabled": m.Enabled, "roundtable_enabled": m.RoundtableEnabled,
	"moderator_enabled": m.ModeratorEnabled, "priority": m.Priority,
	}
}

func listModels(provider string, onlyRT bool) []dbModel {
	q := `SELECT id,provider,model_id,display_name,short_label,enabled,roundtable_enabled,moderator_enabled,priority FROM rt_models WHERE 1=1`
	args := []interface{}{}
	if provider != "" {
		q += ` AND provider=?`
		args = append(args, provider)
	}
	if onlyRT {
		q += ` AND enabled=1 AND roundtable_enabled=1`
	}
	q += ` ORDER BY priority ASC, display_name ASC`
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []dbModel{}
	for rows.Next() {
		if m, err := scanModel(rows); err == nil {
			out = append(out, m)
		}
	}
	return out
}

func rtModelCatalog() []dbModel {
	usable := map[string]bool{}
	for _, p := range configuredProviders(providerRegistry()) {
		usable[p] = true
	}
	out := []dbModel{}
	for _, m := range listModels("", true) {
		if usable[m.Provider] {
			out = append(out, m)
		}
	}
	return out
}

var reModelIDStrict = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:+-]{0,127}$`)

// ── Daily OpenRouter quota ─────────────────────────────────────────

func orQuotaPeek() (used, limit int) {
	limit = asInt(getSetting("rt_daily_quota", "50"), 50)
	if limit <= 0 {
		return 0, 0
	}
	today := todayUTC()
	var date string
	var n string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key='or_quota_date'`).Scan(&date); err != nil {
		date = ""
	}
	if date == today {
		_ = db.QueryRow(`SELECT value FROM settings WHERE key='or_calls_today'`).Scan(&n)
	}
	return asInt(n, 0), limit
}

func orQuotaReserve(n int) (ok bool, used, limit int) {
	dbWriteMu.Lock()
	defer dbWriteMu.Unlock()
	limit = asInt(getSetting("rt_daily_quota", "50"), 50)
	if limit <= 0 {
		return true, 0, 0
	}
	today := todayUTC()
	var date string
	var s string
	_ = db.QueryRow(`SELECT value FROM settings WHERE key='or_quota_date'`).Scan(&date)
	if date == today {
		_ = db.QueryRow(`SELECT value FROM settings WHERE key='or_calls_today'`).Scan(&s)
	}
	used = asInt(s, 0)
	if used+n > limit {
		return false, used, limit
	}
	used += n
	tx, err := db.Begin()
	if err != nil {
		return false, used, limit
	}
	defer tx.Rollback()
	now := nowISO()
	_, _ = tx.Exec(`INSERT OR REPLACE INTO settings (key,value,updated_at) VALUES ('or_calls_today',?,?)`, fmt.Sprint(used), now)
	_, _ = tx.Exec(`INSERT OR REPLACE INTO settings (key,value,updated_at) VALUES ('or_quota_date',?,?)`, today, now)
	if tx.Commit() != nil {
		return false, used, limit
	}
	return true, used, limit
}

// ── Retention cleanup (hourly, like main.py) ───────────────────────

func metricCleanup() {
	now := time.Now()
	metricCleanupMu.Lock()
	if now.Before(metricCleanupNextAt) {
		metricCleanupMu.Unlock()
		return
	}
	metricCleanupNextAt = now.Add(time.Hour)
	metricCleanupMu.Unlock()

	cutoff := cutoff30()
	statements := []struct {
		sql  string
		args []interface{}
	}{
		{`DELETE FROM api_metrics WHERE created_at < ?`, []interface{}{cutoff}},
		{`DELETE FROM auth_tokens WHERE expires_at < ?`, []interface{}{now.UTC().Format(time.RFC3339Nano)}},
		{`DELETE FROM roundtable_sessions WHERE created_at < ?`, []interface{}{cutoff}},
		{`DELETE FROM sessions WHERE updated_at < ?`, []interface{}{cutoff}},
	}
	for _, s := range statements {
		if _, err := db.Exec(s.sql, s.args...); err != nil {
			log.Printf("retention cleanup: %v", err)
		}
	}
}
