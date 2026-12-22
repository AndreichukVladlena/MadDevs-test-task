package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"maddevs.test/payments/internal/operator"
)

func TestLoadMockConfig(t *testing.T) {
	t.Setenv("MOCK_SERVICE_TOKEN", strings.Repeat("12", 32))
	t.Setenv("MOCK_TEST_TOKEN", strings.Repeat("34", 32))
	t.Setenv("MOCK_WEBHOOK_SECRET", strings.Repeat("ab", 32))
	t.Setenv("MOCK_WEBHOOK_URL", mockWebhookURL)
	t.Setenv("MOCK_TEST_MODE", "false")
	cfg, err := loadMockConfig()
	if err != nil || cfg.testToken != "" || string(cfg.webhookSecret) != strings.Repeat("\xab", 32) {
		t.Fatal("неверная конфигурация без тестового режима")
	}
	t.Setenv("MOCK_TEST_MODE", "true")
	cfg, err = loadMockConfig()
	if err != nil || cfg.testToken == "" {
		t.Fatal("не настроен токен контроллера")
	}
	for name, value := range map[string]string{
		"MOCK_TEST_TOKEN":     "",
		"MOCK_SERVICE_TOKEN":  strings.Repeat("AB", 32),
		"MOCK_WEBHOOK_SECRET": "строка вместо hex",
		"MOCK_WEBHOOK_URL":    "http://example.invalid",
		"MOCK_TEST_MODE":      "maybe",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if _, err := loadMockConfig(); err == nil {
				t.Fatal("принята неверная настройка")
			}
		})
	}
}

func TestMockRoutingWithCommonMiddleware(t *testing.T) {
	check := func(context.Context) error { return nil }
	var service operator.Service
	for _, tc := range []struct {
		method, path, testToken, allow string
		want                           int
	}{
		{"GET", "/healthz", "", "", 200},
		{"GET", "/readyz", "", "", 200},
		{"GET", "/unknown", "", "", 404},
		{"GET", "/payments/lookup", "", "POST", 405},
		{"POST", "/payments", "", "", 401},
		{"PUT", "/test/faults", "", "", 404},
		{"GET", "/test/faults", "test", "PUT", 405},
		{"PUT", "/test/faults", "test", "", 401},
		{"POST", "/test/payments/invalid/status", "", "", 404},
		{"POST", "/test/events/invalid/deliver", "", "", 404},
	} {
		h := mockHandler(check, service, mockConfig{serviceToken: "service", testToken: tc.testToken})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.want || w.Header().Get("Allow") != tc.allow || !json.Valid(w.Body.Bytes()) {
			t.Errorf("%s %s: статус %d, Allow %q, тело %q", tc.method, tc.path, w.Code, w.Header().Get("Allow"), w.Body)
		}
		if w.Header().Get("X-Request-Id") == "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s: отсутствуют общие заголовки", tc.method, tc.path)
		}
	}
}
