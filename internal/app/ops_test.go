package app

import (
	"strings"
	"testing"
	"time"
)

func TestLoadOpsConfig(t *testing.T) {
	for _, name := range []string{"SHOP_OPS_TOKEN", "SHOP_RECONCILE_AUTO", "SHOP_RECONCILE_INTERVAL",
		"SHOP_RECONCILE_BATCH_SIZE", "SHOP_RECONCILE_PARALLELISM", "SHOP_RECONCILE_CYCLE_TIMEOUT",
		"SHOP_BUYER_TOKEN", "MOCK_SERVICE_TOKEN", "MOCK_TEST_TOKEN", "MOCK_WEBHOOK_SECRET"} {
		t.Setenv(name, "")
	}
	want := opsConfig{automatic: true, interval: 30 * time.Second, batchSize: 25,
		parallelism: 2, cycleTimeout: 20 * time.Second}
	if got, err := loadOpsConfig(); got != want || err != nil {
		t.Fatalf("unexpected defaults (error %v)", err)
	}

	token := strings.Repeat("ab", 32)
	t.Setenv("SHOP_OPS_TOKEN", token)
	t.Setenv("SHOP_RECONCILE_AUTO", "false")
	t.Setenv("SHOP_RECONCILE_INTERVAL", "45s")
	t.Setenv("SHOP_RECONCILE_BATCH_SIZE", "2")
	t.Setenv("SHOP_RECONCILE_PARALLELISM", "1")
	t.Setenv("SHOP_RECONCILE_CYCLE_TIMEOUT", "750ms")
	want = opsConfig{token: token, interval: 45 * time.Second, batchSize: 2,
		parallelism: 1, cycleTimeout: 750 * time.Millisecond}
	if got, err := loadOpsConfig(); got != want || err != nil {
		t.Fatalf("unexpected settings (error %v)", err)
	}
	for _, tc := range []struct{ name, value string }{
		{"SHOP_OPS_TOKEN", "invalid"},
		{"SHOP_BUYER_TOKEN", strings.ToUpper(token)},
		{"MOCK_SERVICE_TOKEN", token},
		{"MOCK_TEST_TOKEN", token},
		{"MOCK_WEBHOOK_SECRET", token},
		{"SHOP_RECONCILE_AUTO", "yes"},
		{"SHOP_RECONCILE_INTERVAL", "0s"},
		{"SHOP_RECONCILE_BATCH_SIZE", "26"},
		{"SHOP_RECONCILE_PARALLELISM", "3"},
		{"SHOP_RECONCILE_CYCLE_TIMEOUT", "20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.name, tc.value)
			if _, err := loadOpsConfig(); err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Fatal("expected setting name in configuration error")
			}
		})
	}
}
