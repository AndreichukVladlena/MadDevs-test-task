package panel

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestTabSessions(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		want := map[string]string{"/api/me": "buyer", "/api/orders": "buyer", "/ops/reconciliations": "ops", "/test/dashboard": "operator", "/payments": "service"}[r.URL.Path]
		if want == "" || r.Header.Get("X-Demo-Token") != want {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(200)
	})
	now := time.Now()
	h := withSessions(mux, func() time.Time { return now })
	call := func(method, path, token, ticket string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		if token != "" {
			r.Header.Set("X-Demo-Token", token)
			r.Header.Set("X-Demo-Remember", "1")
		}
		if ticket != "" {
			r.Header.Set("X-Demo-Session", ticket)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d", method, path, w.Code, want)
		}
		return w.Header().Get("X-Demo-Session")
	}
	if call("GET", "/api/me", "bad", "", 401) != "" || call("POST", "/payments", "service", "", 200) != "" {
		t.Fatal("unexpected session")
	}
	b := call("GET", "/api/me", "buyer", "", 200)
	o := call("GET", "/ops/reconciliations", "ops", "", 200)
	p := call("GET", "/test/dashboard", "operator", "", 200)
	if b == "" || o == "" || p == "" || b == o || b == "buyer" {
		t.Fatal("expected independent opaque sessions")
	}
	call("POST", "/api/orders", "", b, 200)
	call("GET", "/ops/reconciliations", "", b, 401)
	call("GET", "/api/me", "", o, 401)
	call("GET", "/api/me", "buyer", o, 401)
	call("GET", "/test/dashboard", "", p, 200)
	call("DELETE", "/panel/session", "", b, 204)
	call("GET", "/api/me", "", b, 401)
	call("GET", "/ops/reconciliations", "", o, 200)
	now = now.Add(time.Hour)
	call("GET", "/ops/reconciliations", "", o, 401)
}
