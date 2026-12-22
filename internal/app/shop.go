package app

import (
	"encoding/hex"
	"errors"
	"os"
	"strings"

	"maddevs.test/payments/internal/shopapi"
)

// The buyer token is bound to the wallet seeded for A02.
const demoOwnerID = "11111111-1111-4111-8111-111111111111"

type shopConfig struct {
	serviceToken string
	api          shopapi.Config
}

func loadShopConfig() (shopConfig, error) {
	cfg := shopConfig{
		serviceToken: os.Getenv("MOCK_SERVICE_TOKEN"),
		api: shopapi.Config{
			OwnerID:    demoOwnerID,
			BuyerToken: os.Getenv("SHOP_BUYER_TOKEN"),
		},
	}
	if _, err := decodeMockSecret("MOCK_SERVICE_TOKEN", cfg.serviceToken); err != nil {
		return shopConfig{}, err
	}
	if _, err := decodeMockSecret("SHOP_BUYER_TOKEN", cfg.api.BuyerToken); err != nil {
		return shopConfig{}, err
	}
	var err error
	cfg.api.WebhookSecret, err = decodeMockSecret("MOCK_WEBHOOK_SECRET", os.Getenv("MOCK_WEBHOOK_SECRET"))
	if err != nil {
		return shopConfig{}, err
	}
	webhookHex := hex.EncodeToString(cfg.api.WebhookSecret)
	if strings.EqualFold(cfg.api.BuyerToken, cfg.serviceToken) ||
		strings.EqualFold(cfg.api.BuyerToken, webhookHex) ||
		strings.EqualFold(cfg.serviceToken, webhookHex) {
		return shopConfig{}, errors.New("токен покупателя, сервисный токен и секрет вебхука должны различаться")
	}
	return cfg, nil
}
