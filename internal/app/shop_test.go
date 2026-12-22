package app

import (
	"bytes"
	"strings"
	"testing"

	"maddevs.test/payments/internal/mockclient"
	"maddevs.test/payments/internal/shop"
)

var _ shop.Gateway = (*mockclient.Client)(nil)

func TestLoadShopConfig(t *testing.T) {
	buyer := strings.Repeat("a1", 32)
	service := strings.Repeat("b2", 32)
	webhook := strings.Repeat("c3", 32)
	t.Setenv("SHOP_BUYER_TOKEN", buyer)
	t.Setenv("MOCK_SERVICE_TOKEN", service)
	t.Setenv("MOCK_WEBHOOK_SECRET", webhook)
	t.Setenv("MOCK_TEST_TOKEN", "")
	cfg, err := loadShopConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.api.OwnerID != "11111111-1111-4111-8111-111111111111" ||
		cfg.api.BuyerToken != buyer || cfg.serviceToken != service ||
		!bytes.Equal(cfg.api.WebhookSecret, bytes.Repeat([]byte{0xc3}, 32)) {
		t.Fatal("wrong owner or credentials")
	}

	for _, tc := range []struct{ env, value string }{
		{"SHOP_BUYER_TOKEN", ""},
		{"SHOP_BUYER_TOKEN", "non-hex"},
		{"SHOP_BUYER_TOKEN", strings.ToUpper(service)},
		{"SHOP_BUYER_TOKEN", strings.ToUpper(webhook)},
		{"MOCK_SERVICE_TOKEN", ""},
		{"MOCK_SERVICE_TOKEN", strings.ToUpper(webhook)},
		{"MOCK_WEBHOOK_SECRET", "aa"},
	} {
		t.Run(tc.env, func(t *testing.T) {
			t.Setenv(tc.env, tc.value)
			_, err := loadShopConfig()
			if err == nil {
				t.Fatal("accepted invalid configuration")
			}
			for _, secret := range []string{buyer, service, webhook} {
				if strings.Contains(strings.ToLower(err.Error()), secret) {
					t.Fatal("error disclosed secret")
				}
			}
		})
	}
}
