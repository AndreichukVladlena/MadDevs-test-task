package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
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
		{"POST", "/readyz", true, false, 405},
		{"GET", "/unknown", true, false, 404},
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
