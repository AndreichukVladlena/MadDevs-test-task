package app

import (
	"strings"
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	t.Setenv("PGHOST", "db")
	t.Setenv("PGPORT", "5432")
	t.Setenv("PGDATABASE", "payments")
	t.Setenv("PGUSER", "shop_app")
	t.Setenv("PGPASSWORD", "test-only@:/?%")

	for mode, table := range map[string]string{"shop": "shop.wallets", "mock": "mock.mock_payments"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("PGUSER", mode+"_app")
			cfg, err := loadConfig([]string{mode})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(cfg.probe, table) || cfg.db.User != mode+"_app" ||
				cfg.db.Database != "payments" || cfg.db.Host != "db" || cfg.db.Port != 5432 ||
				cfg.db.Password != "test-only@:/?%" || cfg.db.ConnectTimeout != 2*time.Second {
				t.Fatal("неверные настройки подключения или таблица")
			}
		})
	}

	for _, args := range [][]string{nil, {"other"}, {"shop", "mock"}} {
		if _, err := loadConfig(args); err == nil {
			t.Errorf("приняты аргументы %v", args)
		}
	}
	for _, tc := range [][2]string{
		{"PGHOST", ""}, {"PGHOST", "db,other"}, {"PGPORT", "0"}, {"PGPORT", "65536"},
		{"PGPORT", "bad"}, {"PGDATABASE", "  "}, {"PGUSER", "mock_app"},
		{"PGUSER", "postgres"}, {"PGPASSWORD", ""},
	} {
		t.Run(tc[0], func(t *testing.T) {
			t.Setenv(tc[0], tc[1])
			_, err := loadConfig([]string{"shop"})
			if err == nil || !strings.Contains(err.Error(), tc[0]) || strings.Contains(err.Error(), "test-only") {
				t.Error("ожидалась ошибка конфигурации без пароля")
			}
		})
	}
}
