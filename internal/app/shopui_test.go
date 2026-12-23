package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"maddevs.test/payments/internal/shopui"
)

func TestBuyerPageRoutes(t *testing.T) {
	shop := handlerWithRoutes(nil, shopui.Register)
	other := handler(nil)
	for _, tc := range []struct {
		path, mime, content string
	}{
		{"/", "text/html", "/assets/app.mjs"},
		{"/assets/style.css", "text/css", ".balance"},
		{"/assets/app.mjs", "text/javascript", "client.subscribe"},
		{"/assets/view.mjs", "text/javascript", "export function mount"},
		{"/assets/client.mjs", "text/javascript", "export function createClient"},
	} {
		for _, method := range []string{"GET", "HEAD", "POST"} {
			w := httptest.NewRecorder()
			shop.ServeHTTP(w, httptest.NewRequest(method, tc.path, nil))
			h := w.Header()
			if h.Get("Cache-Control") != "no-store" || h.Get("X-Request-Id") == "" {
				t.Fatal("missing response metadata", tc.path)
			}
			if method == "POST" {
				if w.Code != 405 || h.Get("Allow") != "GET, HEAD" || h.Get("Content-Type") != "application/json" || !json.Valid(w.Body.Bytes()) {
					t.Fatal("invalid method response", tc.path)
				}
				continue
			}
			if w.Code != 200 || h.Get("Content-Type") != tc.mime+"; charset=utf-8" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") == "" {
				t.Fatal("invalid response headers", tc.path, h)
			}
			if method == "GET" && !strings.Contains(w.Body.String(), tc.content) || method == "HEAD" && w.Body.Len() != 0 {
				t.Fatal("unexpected response body", method, tc.path)
			}
		}
		assertMissingUI(t, other, tc.path)
	}
	for _, path := range []string{"/assets/", "/assets/.env", "/assets/index.html", "/other", "/api/unknown"} {
		assertMissingUI(t, shop, path)
	}
}

func assertMissingUI(t *testing.T, h http.Handler, path string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if w.Code != 404 || w.Header().Get("Content-Type") != "application/json" || !json.Valid(w.Body.Bytes()) {
		t.Fatal("expected JSON 404", path)
	}
}
