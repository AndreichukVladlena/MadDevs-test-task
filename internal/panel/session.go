package panel

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
)

const sessionHeader = "X-Demo-Session"

type tabSession struct {
	token, scope string
	until        time.Time
}

// Only the three authenticated read handlers can grant a tab session.
// A failed login, a service request or a command never creates one.
type loginWriter struct {
	http.ResponseWriter
	grant func() string
}

func (w loginWriter) WriteHeader(status int) {
	if status == http.StatusOK {
		if id := w.grant(); id != "" {
			w.Header().Set(sessionHeader, id)
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func WithSessions(mux *http.ServeMux) http.Handler {
	return withSessions(mux, time.Now)
}

func withSessions(mux *http.ServeMux, now func() time.Time) http.Handler {
	var mu sync.Mutex
	sessions := make(map[string]tabSession)
	scopes := map[string]string{
		"/api/me": "/api/", "/ops/reconciliations": "/ops/", "/test/dashboard": "/test/",
	}
	issue := func(token, scope string) string {
		mu.Lock()
		defer mu.Unlock()
		t := now()
		for key, s := range sessions {
			if !t.Before(s.until) {
				delete(sessions, key)
			}
		}
		if len(sessions) >= 512 {
			return "" // The original login still works in memory.
		}
		var b [32]byte
		rand.Read(b[:])
		id := hex.EncodeToString(b[:])
		sessions[id] = tabSession{token, scope, t.Add(time.Hour)}
		return id
	}
	mux.HandleFunc("/panel/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			w.Header().Set("Allow", "DELETE")
			w.WriteHeader(405)
			w.Write([]byte(`{"error":{"code":"method_not_allowed","retryable":false}}`))
			return
		}
		if ids := r.Header.Values(sessionHeader); len(ids) == 1 {
			mu.Lock()
			delete(sessions, ids[0])
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids, tokens := r.Header.Values(sessionHeader), r.Header.Values("X-Demo-Token")
		if len(ids) > 0 {
			// Never fall back to another credential on an ambiguous request.
			r.Header.Del("X-Demo-Token")
			if len(ids) == 1 && len(tokens) == 0 {
				mu.Lock()
				s, ok := sessions[ids[0]]
				mu.Unlock()
				if ok && now().Before(s.until) && strings.HasPrefix(r.URL.Path, s.scope) {
					r.Header.Set("X-Demo-Token", s.token)
				}
			}
		} else if scope := scopes[r.URL.Path]; scope != "" && r.Method == http.MethodGet &&
			len(tokens) == 1 && r.Header.Get("X-Demo-Remember") == "1" {
			w = loginWriter{w, func() string { return issue(tokens[0], scope) }}
		}
		mux.ServeHTTP(w, r)
	})
}
