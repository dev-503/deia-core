package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// readFileSelf resolves a file next to the executable first, then the working dir.
func readFileSelf(name string) ([]byte, error) {
	exe, err := os.Executable()
	if err == nil {
		b, e := os.ReadFile(filepath.Join(filepath.Dir(exe), name))
		if e == nil {
			return b, nil
		}
	}
	return os.ReadFile(name)
}

func requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !validateAdminToken(getAdminToken(r)) {
			writeHTTPError(w, http.StatusUnauthorized, "Unauthorized", nil)
			return
		}
		next(w, r)
	}
}

func setupRoutes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		// Lightweight liveness/readiness probe: no DB query, no secrets.
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /", rootHandler)
	mux.HandleFunc("GET /api/visitor", visitorHandler)
	mux.HandleFunc("GET /fonts/{fname}", fontHandler)

	mux.HandleFunc("GET /api/settings", settingsGet)
	mux.HandleFunc("POST /api/settings", requireAdmin(settingsPost))

	mux.HandleFunc("POST /api/admin/login", adminLogin)
	mux.HandleFunc("POST /api/admin/logout", adminLogout)
	mux.HandleFunc("GET /api/admin/me", adminMe)
	mux.HandleFunc("POST /api/admin/change-password", requireAdmin(adminChangePassword))
	mux.HandleFunc("GET /api/admin/dashboard", requireAdmin(dashboardHandler))

	mux.HandleFunc("GET /api/admin/models", requireAdmin(adminListModels))
	mux.HandleFunc("POST /api/admin/models", requireAdmin(adminCreateModel))
	mux.HandleFunc("PATCH /api/admin/models/{mid}", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("mid"))
		adminUpdateModel(w, r, id)
	}))
	mux.HandleFunc("DELETE /api/admin/models/{mid}", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("mid"))
		adminDeleteModel(w, r, id)
	}))

	mux.HandleFunc("GET /api/buttons", buttonsGet)
	mux.HandleFunc("POST /api/buttons", requireAdmin(buttonsPost))
	mux.HandleFunc("DELETE /api/buttons/{id}", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		buttonsDelete(w, r, id)
	}))

	mux.HandleFunc("GET /api/sessions", sessionsList)
	mux.HandleFunc("POST /api/sessions", sessionsCreate)
	mux.HandleFunc("PATCH /api/sessions/{sid}", func(w http.ResponseWriter, r *http.Request) {
		sessionsUpdate(w, r, r.PathValue("sid"))
	})
	mux.HandleFunc("DELETE /api/sessions/{sid}", func(w http.ResponseWriter, r *http.Request) {
		sessionsDelete(w, r, r.PathValue("sid"))
	})
	mux.HandleFunc("GET /api/sessions/{sid}/messages", func(w http.ResponseWriter, r *http.Request) {
		messagesGet(w, r, r.PathValue("sid"))
	})
	mux.HandleFunc("POST /api/sessions/{sid}/messages", func(w http.ResponseWriter, r *http.Request) {
		messagesPost(w, r, r.PathValue("sid"))
	})

	mux.HandleFunc("POST /api/chat", chatProxy)
	mux.HandleFunc("POST /api/roundtable", roundtableHandler)
	mux.HandleFunc("GET /api/roundtable/quota", rtQuotaHandler)
	mux.HandleFunc("GET /api/roundtable/sessions", rtSessionsList)
	mux.HandleFunc("GET /api/roundtable/sessions/{rid}", func(w http.ResponseWriter, r *http.Request) {
		rtSessionDetail(w, r, r.PathValue("rid"))
	})
	mux.HandleFunc("POST /api/roundtable/models/refresh", requireAdmin(rtModelsRefresh))
	mux.HandleFunc("GET /api/roundtable/config", rtConfigHandler)

	mux.HandleFunc("GET /api/business/profile", businessProfileGet)
	mux.HandleFunc("PUT /api/business/profile", businessProfilePut)
	mux.HandleFunc("DELETE /api/business/profile", businessProfileDelete)

	// Order: security headers/CORS/CSRF -> rate limit -> routing.
	return securityMiddleware(rateLimitMiddleware(mux))
}

func main() {
	if err := openDB(); err != nil {
		log.Fatalf("database init: %v", err)
	}
	loadHTML()
	warmModels()

	srv := &http.Server{
		Addr:              host + ":" + port,
		Handler:           setupRoutes(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	done := make(chan os.Signal, 1)
	signal.Notify(done, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-done
		log.Printf("received %s — shutting down", strings.ToUpper(sig.String()))
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("shutdown error: %v", err)
		}
	}()
	log.Printf("chatbot listening on %s (DB=%s)", srv.Addr, dbPath)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("listen: %v", err)
	}
	log.Print("stopped")
}
