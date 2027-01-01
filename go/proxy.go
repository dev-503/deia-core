package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

var rrCounter int64

var upstreamClient = &http.Client{
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 90 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   30,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	},
	// Timeout=0 so long SSE streams are not killed mid-response;
	// non-streaming / roundtable calls bound themselves via request context.
}

func sanitizeInboundMessages(raw interface{}) []map[string]interface{} {
	out := []map[string]interface{}{}
	items, ok := raw.([]interface{})
	if !ok {
		return out
	}
	start := 0
	if len(items) > maxChatMessages {
		start = len(items) - maxChatMessages
	}
	for _, item := range items[start:] {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		role, ok1 := m["role"].(string)
		content, ok2 := m["content"].(string)
		if !ok1 || !ok2 || (role != "user" && role != "assistant") {
			continue
		}
		if len(content) > maxMessageChars {
			content = truncate(content, maxMessageChars)
		}
		if strings.TrimSpace(content) == "" {
			continue
		}
		out = append(out, map[string]interface{}{"role": role, "content": content})
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeHTTPError(w http.ResponseWriter, status int, message string, headers map[string]string) {
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	writeJSON(w, status, map[string]interface{}{
		"detail": message,
		"error":  map[string]interface{}{"message": message, "status": status},
	})
}

func cachedChatStream(w http.ResponseWriter, text, model string, cacheHit bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	if cacheHit {
		w.Header().Set("X-Cache", "HIT")
	}
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	created := time.Now().Unix()
	chunk := map[string]interface{}{
		"id": "cache-hit", "object": "chat.completion.chunk", "created": created,
		"model": model,
		"choices": []interface{}{map[string]interface{}{
			"index": 0, "delta": map[string]interface{}{"role": "assistant", "content": text},
			"finish_reason": nil,
		}},
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", jsonStringUnicode(chunk))
	if flusher != nil {
		flusher.Flush()
	}
	final := map[string]interface{}{
		"id": "cache-hit", "object": "chat.completion.chunk", "created": created,
		"model": model,
		"choices": []interface{}{map[string]interface{}{
			"index": 0, "delta": map[string]interface{}{}, "finish_reason": "stop",
		}},
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", jsonStringUnicode(final))
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

type sseLineObserver struct {
	metric *apiAttempt
	parts  []string
	size   int
	done   bool
	over   bool
}

func (o *sseLineObserver) line(line string) {
	if line == "" {
		o.flush()
		return
	}
	if strings.HasPrefix(line, "data:") {
		data := strings.TrimPrefix(line, "data:")
		if strings.HasPrefix(data, " ") {
			data = data[1:]
		}
		o.size += len(data)
		if o.size <= 262144 && !o.over {
			o.parts = append(o.parts, data)
		} else {
			o.parts = nil
			o.over = true
		}
	}
}

func (o *sseLineObserver) flush() {
	parts, over := o.parts, o.over
	o.parts, o.size, o.over = nil, 0, false
	if over {
		o.metric.fail("invalid_response")
		return
	}
	if len(parts) == 0 {
		return
	}
	data := strings.TrimSpace(strings.Join(parts, "\n"))
	if data == "[DONE]" {
		o.done = true
		return
	}
	var m interface{}
	if err := json.Unmarshal([]byte(data), &m); err != nil {
		o.metric.fail("invalid_response")
		return
	}
	o.metric.observe(m)
}

func chatProxy(w http.ResponseWriter, r *http.Request) {
	var body map[string]interface{}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&body); err != nil || body == nil {
		writeHTTPError(w, http.StatusBadRequest, "بدنهٔ درخواست نامعتبر است", nil)
		return
	}

	data := allSettings()
	orProvider := strings.TrimSpace(data["or_provider"])
	if orProvider == "" {
		orProvider = "openrouter"
	}
	reg := providersFromSettings(data)
	dbModel := data["or_model"]
	dbStream := data["or_stream"] == "true"
	dbSysPrompt := data["or_sysprompt"]
	dbWebsearch := data["or_websearch"] == "true"
	wsProvider := data["ws_provider"]
	if wsProvider == "" {
		wsProvider = "openrouter"
	}
	braveKey := strings.TrimSpace(data["brave_apikey"])
	braveCount := asInt(data["brave_count"], 5)
	serperKey := strings.TrimSpace(data["serper_apikey"])
	serperCount := asInt(data["serper_count"], 5)
	keenableKey := strings.TrimSpace(data["keenable_apikey"])
	keenableCount := asInt(data["keenable_count"], 5)

	// ── Pick upstream provider ───────────────────────────────────────
	var chosen string
	if orProvider == "roundrobin" {
		pool := configuredProviders(reg)
		if len(pool) == 0 {
			writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
				"error": map[string]interface{}{
					"message": "حالت Round-Robin به حداقل یک کلید پروایدر نیاز دارد.", "status": 503,
				},
			})
			return
		}
		n := atomic.AddInt64(&rrCounter, 1)
		chosen = pool[int(n)%len(pool)]
	} else {
		chosen = defaultIfEmpty(orProvider, "openrouter")
	}
	apiBaseURL, apiKey, activeProvider, err := resolveProvider(reg, chosen)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
			"error": map[string]interface{}{"message": scrub(err.Error()), "status": 503},
		})
		return
	}

	model := asString(body["model"], "")
	if model == "" {
		model = dbModel
	}
	if model == "" {
		model = "anthropic/claude-opus-4"
	}
	useStream, ok := body["stream"].(bool)
	if !ok {
		useStream = dbStream
	}
	systemPrompt := asString(body["system"], "")
	if systemPrompt == "" {
		systemPrompt = dbSysPrompt
	}
	clientWS, hasWS := body["web_search"]
	useWebSearch := dbWebsearch
	if hasWS {
		useWebSearch = asBool(clientWS, false)
	}

	log.Printf("Chat: model=%s stream=%v web_search=%v ws=%s provider=%s", model, useStream, useWebSearch, wsProvider, activeProvider)

	// ── Web search: fetch results first ────────────────────────────────
	webContext := ""
	if useWebSearch && (wsProvider == "brave" || wsProvider == "serper" || wsProvider == "keenable") {
		key, count := braveKey, braveCount
		if wsProvider == "serper" {
			key, count = serperKey, serperCount
		} else if wsProvider == "keenable" {
			key, count = keenableKey, keenableCount
		}
		if key == "" && wsProvider != "keenable" {
			msg := "Brave Search API Key تنظیم نشده."
			if wsProvider == "serper" {
				msg = "Serper API Key تنظیم نشده."
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
				"error": map[string]interface{}{"message": msg, "status": 503},
			})
			return
		}
		msgs, _ := body["messages"].([]interface{})
		query := ""
		for i := len(msgs) - 1; i >= 0; i-- {
			if m, ok := msgs[i].(map[string]interface{}); ok && asString(m["role"], "") == "user" {
				query = asString(m["content"], "")
				break
			}
		}
		if query != "" {
			var searchErr error
			switch wsProvider {
			case "brave":
				webContext, searchErr = braveSearch(query, key, count)
			case "serper":
				webContext, searchErr = serperSearch(query, key, count)
			case "keenable":
				webContext, searchErr = keenableSearch(query, key, count)
			}
			if searchErr != nil {
				log.Printf("Web search failed: %v", searchErr)
				webContext = fmt.Sprintf("[Web search failed: %v]", searchErr)
			}
		}
	}

	// ── Build upstream body ────────────────────────────────────────────
	maxTokens := asInt(body["max_tokens"], 0)
	if maxTokens > maxChatTokens || maxTokens <= 0 {
		maxTokens = maxChatTokens
	}
	orBody := map[string]interface{}{
		"model": model, "messages": []interface{}{}, "stream": useStream, "max_tokens": maxTokens,
	}
	effectiveSystem := systemPrompt
	if useWebSearch {
		if (wsProvider == "brave" || wsProvider == "serper" || wsProvider == "keenable") && webContext != "" {
			label := "real-time web search results"
			if wsProvider == "serper" {
				label = "real-time web search results from Google Serper"
			} else if wsProvider == "keenable" {
				label = "real-time web search results from Keenable"
			}
			effectiveSystem += "\n\nYou have access to the following " + label + ". " +
				"Use them to answer accurately. Always cite sources (site name or URL).\n\n" +
				"--- WEB SEARCH RESULTS ---\n" + webContext + "\n--- END OF RESULTS ---"
		} else if wsProvider == "openrouter" && activeProvider == "openrouter" {
			orBody["plugins"] = []interface{}{map[string]interface{}{"id": "web"}}
			effectiveSystem += "\n\nYou have access to real-time web search results. " +
				"Use them to provide accurate, up-to-date answers. Cite sources."
		}
	}
	if effectiveSystem != "" {
		msgs := orBody["messages"].([]interface{})
		msgs = append(msgs, map[string]interface{}{"role": "system", "content": effectiveSystem})
		orBody["messages"] = msgs
	}
	for _, m := range sanitizeInboundMessages(body["messages"]) {
		orBody["messages"] = append(orBody["messages"].([]interface{}), m)
	}

	// ── Response cache ─────────────────────────────────────────────────
	var cacheKeyStr string
	if !useWebSearch {
		cacheKeyStr = cacheKey("chat", apiBaseURL, model, orBody["messages"], orBody["max_tokens"])
		if cached := cacheGet(cacheKeyStr); cached != nil {
			if m, ok := cached.(map[string]interface{}); ok {
				if text, ok := m["text"].(string); ok && text != "" {
					log.Printf("Chat cache hit (model=%s, %d chars)", model, len(text))
					if useStream {
						cachedChatStream(w, text, model, true)
					} else {
						writeJSON(w, http.StatusOK, map[string]interface{}{
							"id": "cache-hit", "object": "chat.completion", "created": time.Now().Unix(),
							"model": model, "cached": true,
							"choices": []interface{}{map[string]interface{}{
								"index": 0,
								"message": map[string]interface{}{"role": "assistant", "content": text},
								"finish_reason": "stop",
							}},
							"usage": map[string]interface{}{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
						})
					}
					return
				}
			}
		}
	}

	provider := metricProviderForBase(apiBaseURL)
	payloadBytes, _ := json.Marshal(orBody)
	upstreamURL := strings.TrimRight(apiBaseURL, "/") + "/chat/completions"

	if useStream {
		chatStreamProxy(w, r, upstreamURL, apiKey, model, provider, payloadBytes, cacheKeyStr)
	} else {
		chatJSONProxy(w, r, upstreamURL, apiKey, model, provider, payloadBytes, cacheKeyStr)
	}
}

func chatJSONProxy(w http.ResponseWriter, r *http.Request, upstreamURL, apiKey, model, provider string, payload []byte, cacheKeyStr string) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(payload))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
			"error": map[string]interface{}{"message": scrub(err.Error(), apiKey), "status": 500},
		})
		return
	}
	setUpstreamHeaders(req, apiKey, false)
	metric := newAPIAttempt("chat", provider, model, apiKey)
	defer metric.finish()
	resp, err := upstreamClient.Do(req)
	if err != nil {
		metric.fail("transport_error")
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
			"error": map[string]interface{}{"message": scrub(err.Error(), apiKey), "status": 500},
		})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	metric.status = resp.StatusCode
	var data interface{}
	if json.Unmarshal(body, &data) == nil {
		metric.observe(data)
	} else {
		metric.fail("invalid_response")
	}
	if resp.StatusCode != 200 {
		metric.fail(metricHTTPCode(resp.StatusCode))
		writeJSON(w, resp.StatusCode, map[string]interface{}{
			"error": map[string]interface{}{"message": scrub(extractUpstreamError(body), apiKey), "status": resp.StatusCode},
		})
		return
	}
	m, _ := data.(map[string]interface{})
	choices, _ := m["choices"].([]interface{})
	if len(choices) == 0 {
		metric.fail("invalid_response")
		writeHTTPError(w, http.StatusBadGateway, "پاسخ سرویس معتبر نیست.", nil)
		return
	}
	if cacheKeyStr != "" && metric.getCode() == "none" {
		if text := metric.fullText(); text != "" {
			cachePut(cacheKeyStr, map[string]interface{}{"text": text})
		}
	}
	writeJSON(w, http.StatusOK, json.RawMessage(body))
}

func extractUpstreamError(body []byte) string {
	var m map[string]interface{}
	if json.Unmarshal(body, &m) == nil {
		if e, ok := m["error"].(map[string]interface{}); ok {
			if msg := asString(e["message"], ""); msg != "" {
				return msg
			}
		}
	}
	return string(body)
}

func setUpstreamHeaders(req *http.Request, apiKey string, stream bool) {
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("HTTP-Referer", "https://chatbot.local")
	req.Header.Set("X-Title", "Deia AI Chatbot")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
}

func chatStreamProxy(w http.ResponseWriter, r *http.Request, upstreamURL, apiKey, model, provider string, payload []byte, cacheKeyStr string) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(payload))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
			"error": map[string]interface{}{"message": scrub(err.Error(), apiKey), "status": 500},
		})
		return
	}
	setUpstreamHeaders(req, apiKey, true)
	metric := newAPIAttempt("chat", provider, model, apiKey)
	resp, err := upstreamClient.Do(req)
	if err != nil {
		metric.fail("transport_error")
		metric.finish()
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
			"error": map[string]interface{}{"message": scrub(err.Error(), apiKey), "status": 500},
		})
		return
	}
	metric.status = resp.StatusCode
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		errBody, _ := io.ReadAll(resp.Body)
		metric.fail(metricHTTPCode(resp.StatusCode))
		var parsed interface{}
		_ = json.Unmarshal(errBody, &parsed)
		metric.observe(parsed)
		metric.finish()
		writeJSON(w, resp.StatusCode, map[string]interface{}{
			"error": map[string]interface{}{"message": scrub(extractUpstreamError(errBody), apiKey), "status": resp.StatusCode},
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	observer := &sseLineObserver{metric: metric}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		observer.line(line)
		_, _ = io.WriteString(w, line+"\n")
		if flusher != nil {
			flusher.Flush()
		}
		if err := r.Context().Err(); err != nil {
			observer.flush()
			metric.fail("cancelled")
			metric.finish()
			return
		}
	}
	observer.flush()
	if !observer.done && metric.getCode() == "none" {
		metric.fail("incomplete_stream")
	} else if cacheKeyStr != "" && observer.done && metric.getCode() == "none" && !metric.textOverflow {
		if text := metric.fullText(); text != "" {
			cachePut(cacheKeyStr, map[string]interface{}{"text": text})
		}
	}
	metric.finish()
}
