package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestProbes(t *testing.T) {
	uuid := regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
	seen := make(map[string]bool)
	for _, tc := range []struct {
		method, path         string
		available, wantCheck bool
		want                 int
	}{
		{"GET", "/healthz", false, false, 200},
		{"GET", "/readyz", true, true, 200},
		{"GET", "/readyz", false, true, 503},
		{"HEAD", "/healthz", false, false, 200},
		{"HEAD", "/readyz", true, true, 200},
	} {
		checked := false
		h := handler(func(ctx context.Context) error {
			checked = true
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 2*time.Second {
				t.Error("нет ограничения времени проверки БД")
			}
			if !tc.available {
				return errors.New("private details")
			}
			return nil
		})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.want || checked != tc.wantCheck {
			t.Errorf("%s %s: статус %d, обращение к БД %t", tc.method, tc.path, w.Code, checked)
		}
		id := w.Header().Get("X-Request-Id")
		if !uuid.MatchString(id) || seen[id] {
			t.Error("ответ без нового UUIDv4")
		}
		seen[id] = true
		if tc.want == 200 || tc.want == 503 {
			if !json.Valid(w.Body.Bytes()) || strings.Contains(w.Body.String(), "private details") {
				t.Error("некорректный ответ проверки")
			}
		}
	}
}

func TestRoutingErrors(t *testing.T) {
	h := handler(func(context.Context) error {
		t.Fatal("routing errors must not query the database")
		return nil
	})
	for _, tc := range []struct {
		method, path string
		status       int
		code, allow  string
	}{
		{"GET", "/unknown", 404, "not_found", ""},
		{"POST", "/unknown", 404, "not_found", ""},
		{"GET", "/readyz/extra", 404, "not_found", ""},
		{"POST", "/readyz", 405, "method_not_allowed", "GET, HEAD"},
		{"DELETE", "/healthz", 405, "method_not_allowed", "GET, HEAD"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			if w.Code != tc.status || w.Header().Get("Allow") != tc.allow {
				t.Errorf("status = %d, Allow = %q", w.Code, w.Header().Get("Allow"))
			}
			if got := w.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q", got)
			}
			if w.Header().Get("X-Request-Id") == "" || w.Header().Get("Cache-Control") != "no-store" {
				t.Error("missing response metadata")
			}
			var got map[string]any
			want := map[string]any{"error": map[string]any{"code": tc.code, "retryable": false}}
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("body = %q, want %v", w.Body.String(), want)
			}
		})
	}
}
