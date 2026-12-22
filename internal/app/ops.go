package app

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type opsConfig struct {
	token        string
	automatic    bool
	interval     time.Duration
	batchSize    int
	parallelism  int
	cycleTimeout time.Duration
}

func loadOpsConfig() (opsConfig, error) {
	cfg := opsConfig{token: os.Getenv("SHOP_OPS_TOKEN"), automatic: true}
	// Older environments can start with the diagnostic routes disabled.
	if cfg.token != "" {
		if _, err := decodeMockSecret("SHOP_OPS_TOKEN", cfg.token); err != nil {
			return opsConfig{}, err
		}
		for _, name := range []string{"SHOP_BUYER_TOKEN", "MOCK_SERVICE_TOKEN", "MOCK_TEST_TOKEN", "MOCK_WEBHOOK_SECRET"} {
			if strings.EqualFold(cfg.token, os.Getenv(name)) {
				return opsConfig{}, fmt.Errorf("SHOP_OPS_TOKEN должен отличаться от %s", name)
			}
		}
	}

	switch os.Getenv("SHOP_RECONCILE_AUTO") {
	case "", "true":
	case "false":
		cfg.automatic = false
	default:
		return opsConfig{}, fmt.Errorf("SHOP_RECONCILE_AUTO должен быть true или false")
	}

	var err error
	cfg.interval, err = opsDuration("SHOP_RECONCILE_INTERVAL", 30*time.Second)
	if err != nil {
		return opsConfig{}, err
	}
	cfg.batchSize, err = opsInt("SHOP_RECONCILE_BATCH_SIZE", 25)
	if err != nil {
		return opsConfig{}, err
	}
	cfg.parallelism, err = opsInt("SHOP_RECONCILE_PARALLELISM", 2)
	if err != nil {
		return opsConfig{}, err
	}
	cfg.cycleTimeout, err = opsDuration("SHOP_RECONCILE_CYCLE_TIMEOUT", 20*time.Second)
	if err != nil {
		return opsConfig{}, err
	}
	return cfg, nil
}

func opsDuration(name string, fallback time.Duration) (time.Duration, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("%s должен содержать положительную длительность (например, 30s)", name)
	}
	return duration, nil
}

func opsInt(name string, maximum int) (int, error) {
	value := os.Getenv(name)
	if value == "" {
		return maximum, nil
	}
	number, err := strconv.Atoi(value)
	if err != nil || number < 1 || number > maximum {
		return 0, fmt.Errorf("%s должен быть целым числом от 1 до %d", name, maximum)
	}
	return number, nil
}
