package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPanelAccess(t *testing.T) {
	for _, tc := range []struct {
		path, controller, token string
		code                    int
	}{
		{"/", "", "", 404}, {"/panel/operator.mjs", "", "", 404}, {"/test/dashboard", "", "", 404},
		{"/", "test", "", 200}, {"/panel/operator.mjs", "test", "", 200},
		{"/test/dashboard", "test", "", 401}, {"/test/dashboard", "test", "service", 403},
		{"/test/dashboard?token=test", "test", "test", 400},
	} {
		h := mockHandler(func(context.Context) error { return nil }, nil, mockConfig{serviceToken: "service", testToken: tc.controller})
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.token != "" {
			r.Header.Set("X-Demo-Token", tc.token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: got %d want %d", tc.path, w.Code, tc.code)
		}
		if tc.code == 200 && (w.Header().Get("Content-Security-Policy") == "" || strings.Contains(w.Body.String(), "SHOP_BUYER_TOKEN")) {
			t.Errorf("panel headers or role leak %s", tc.path)
		}
		if tc.code != 200 && !json.Valid(w.Body.Bytes()) {
			t.Errorf("non-json error %s", tc.path)
		}
	}
}

func TestPanelShopLink(t *testing.T) {
	for port, want := range map[string]string{"": "8080", "18000": "18000", "0": "0", "invalid": "0"} {
		t.Setenv("SHOP_PORT", port)
		h := mockHandler(nil, nil, mockConfig{serviceToken: "service", testToken: "test"})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if !strings.Contains(w.Body.String(), `data-peer-port="`+want+`"`) {
			t.Errorf("wrong shop link for port %q", port)
		}
	}
}
