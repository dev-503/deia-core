package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestChatRoutes(t *testing.T) {
	oldDB, oldPath, oldPassword := db, dbPath, adminPassword
	dbPath = filepath.Join(t.TempDir(), "test.db")
	adminPassword = ""
	t.Cleanup(func() {
		if db != nil && db != oldDB {
			db.Close()
		}
		db, dbPath, adminPassword = oldDB, oldPath, oldPassword
	})
	if err := openDB(); err != nil {
		t.Fatal(err)
	}
	router := setupRoutes()
	visitor := newUUID()
	request := func(t *testing.T, method, path, body string, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, "https://example.test"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "https://example.test")
		r.AddCookie(&http.Cookie{Name: userCookie, Value: visitor})
		r.AddCookie(&http.Cookie{Name: "csrf_token", Value: "test-value"})
		r.Header.Set("X-CSRF-Token", "test-value")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s got %d want %d: %.160s", method, path, w.Code, status, w.Body.String())
		}
		return w.Body.String()
	}
	request(t, "GET", "/healthz", "", 200)
	request(t, "GET", "/api/admin/dashboard", "", 401)
	request(t, "POST", "/api/chat", "{", 400)
	t.Run("chat proxy", func(t *testing.T) {
		if _, err := db.Exec("UPDATE settings SET value='test-key' WHERE key='or_apikey'"); err != nil {
			t.Fatal(err)
		}
		cacheMu.Lock()
		oldCache, oldOrder := respCache, cacheOrder
		respCache, cacheOrder = make(map[string]*cacheEntry), nil
		cacheMu.Unlock()
		t.Cleanup(func() {
			cacheMu.Lock()
			respCache, cacheOrder = oldCache, oldOrder
			cacheMu.Unlock()
		})
		oldClient := upstreamClient
		t.Cleanup(func() { upstreamClient = oldClient })
		calls := 0
		upstreamClient = &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			defer r.Body.Close()
			var payload struct {
				Stream bool
				Model  string
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				return nil, err
			}
			text := `{"choices":[{"message":{"role":"assistant","content":"سلام"}}]}`
			if payload.Stream {
				text = "data: " + `{"choices":[{"delta":{"content":"پاسخ"}}]}` + "\n\ndata: [DONE]\n\n"
			}
			if payload.Model == "invalid" {
				text = "invalid-json"
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(text)), Header: make(http.Header)}, nil
		})}
		for _, tc := range []struct {
			body, want string
			status     int
		}{
			{`{"messages":[{"role":"user","content":"الف"}],"stream":false,"model":"demo-json"}`, "سلام", 200},
			{`{"messages":[{"role":"user","content":"ب"}],"stream":true,"model":"demo-stream"}`, "پاسخ", 200},
			{`{"messages":[{"role":"user","content":"ج"}],"stream":false,"model":"invalid"}`, "error", 502},
		} {
			if result := request(t, "POST", "/api/chat", tc.body, tc.status); !strings.Contains(result, tc.want) {
				t.Fatalf("unexpected response %.150s", result)
			}
		}
		if calls != 3 {
			t.Fatalf("got %d upstream calls", calls)
		}
	})
	var session struct{ ID string }
	if err := json.Unmarshal([]byte(request(t, "POST", "/api/sessions", `{"title":"آزمایش","model":"a"}`, 200)), &session); err != nil || session.ID == "" {
		t.Fatal("missing session", err)
	}
	path := "/api/sessions/" + session.ID + "/messages"
	request(t, "POST", path, `{"role":"invalid","content":"x"}`, 400)
	text := strings.Repeat("س", maxMessageChars-1) + "🙂"
	request(t, "POST", path, `{"role":"user","model":"b","content":"`+text+`"}`, 200)
	request(t, "POST", path, `{"role":"assistant","content":"سلام"}`, 200)
	request(t, "POST", path, `{"role":"user","content":"`+text+`x"}`, 413)
	var messages []struct{ Role, Content string }
	if err := json.Unmarshal([]byte(request(t, "GET", path, "", 200)), &messages); err != nil || len(messages) != 2 || messages[0].Content != text || messages[1].Content != "سلام" {
		t.Fatal("history mismatch", err)
	}
	original := visitor
	visitor = newUUID()
	request(t, "GET", path, "", 403)
	request(t, "POST", path, `{"role":"user","content":"test"}`, 403)
	visitor = original
	if _, err := db.Exec(`CREATE TRIGGER reject_insert BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT,'simulated failure'); END`); err != nil {
		t.Fatal(err)
	}
	request(t, "POST", path, `{"role":"user","model":"rollback","content":"test"}`, 500)
	var model string
	if err := db.QueryRow("SELECT model FROM sessions WHERE id=?", session.ID).Scan(&model); err != nil || model != "b" {
		t.Fatal("metadata rollback failed", model, err)
	}
	request(t, "DELETE", "/api/sessions/"+session.ID, "", 200)
	var n int
	if err := db.QueryRow("SELECT count(*) FROM messages").Scan(&n); err != nil || n != 0 {
		t.Fatal("cascade failed", n, err)
	}
}

func TestUnicodeLimit(t *testing.T) {
	text := strings.Repeat("ت", maxMessageChars-1) + "🙂"
	msgs := sanitizeInboundMessages([]interface{}{map[string]interface{}{"role": "user", "content": text + "x"}})
	if len(msgs) != 1 || msgs[0]["content"] != text || !utf8.ValidString(msgs[0]["content"].(string)) {
		t.Fatal("incorrect Unicode truncation")
	}
}

func TestCachedStream(t *testing.T) {
	w := httptest.NewRecorder()
	cachedChatStream(w, "سلام", "demo", true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "سلام") || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatal(w.Body.String())
	}
}
