package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"maddevs.test/payments/internal/mockapi"
	"maddevs.test/payments/internal/operator"
	"maddevs.test/payments/internal/panel"
)

const mockWebhookURL = "http://shop:8080/webhooks/mock"

type mockConfig struct {
	serviceToken  string
	testToken     string
	webhookURL    string
	webhookSecret []byte
}

func loadMockConfig() (mockConfig, error) {
	cfg := mockConfig{
		serviceToken: os.Getenv("MOCK_SERVICE_TOKEN"),
		webhookURL:   os.Getenv("MOCK_WEBHOOK_URL"),
	}
	if _, err := decodeMockSecret("MOCK_SERVICE_TOKEN", cfg.serviceToken); err != nil {
		return mockConfig{}, err
	}
	var err error
	cfg.webhookSecret, err = decodeMockSecret("MOCK_WEBHOOK_SECRET", os.Getenv("MOCK_WEBHOOK_SECRET"))
	if err != nil {
		return mockConfig{}, err
	}

	switch os.Getenv("MOCK_TEST_MODE") {
	case "", "false":
	case "true":
		cfg.testToken = os.Getenv("MOCK_TEST_TOKEN")
		if _, err := decodeMockSecret("MOCK_TEST_TOKEN", cfg.testToken); err != nil {
			return mockConfig{}, err
		}
	default:
		return mockConfig{}, errors.New("MOCK_TEST_MODE должен быть true или false")
	}
	webhookHex := hex.EncodeToString(cfg.webhookSecret)
	if strings.EqualFold(cfg.serviceToken, webhookHex) ||
		strings.EqualFold(cfg.testToken, cfg.serviceToken) ||
		strings.EqualFold(cfg.testToken, webhookHex) {
		return mockConfig{}, errors.New("значения токенов мока и секрета вебхука должны различаться")
	}
	if cfg.webhookURL != mockWebhookURL {
		return mockConfig{}, fmt.Errorf("MOCK_WEBHOOK_URL должен быть %s", mockWebhookURL)
	}
	return cfg, nil
}

func decodeMockSecret(name, value string) ([]byte, error) {
	b, err := hex.DecodeString(value)
	if err != nil || len(b) != 32 {
		return nil, fmt.Errorf("%s должен содержать 32 байта в hex", name)
	}
	return b, nil
}

func mockHandler(check func(context.Context) error, service operator.Service, cfg mockConfig) http.Handler {
	return handlerWithUI(check, cfg.testToken != "", func(mux *http.ServeMux) {
		if cfg.testToken != "" {
			panel.Register(mux, false)
		}
		mockapi.Register(mux, service, cfg.serviceToken, cfg.testToken)
	})
}
