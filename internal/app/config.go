package app

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

type config struct {
	db    *pgx.ConnConfig
	probe string
}

func loadConfig(args []string) (config, error) {
	if len(args) != 1 || (args[0] != "shop" && args[0] != "mock") {
		return config{}, errors.New("запуск: payments shop | payments mock")
	}
	for _, name := range []string{"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD"} {
		if strings.TrimSpace(os.Getenv(name)) == "" {
			return config{}, fmt.Errorf("не задана переменная %s", name)
		}
	}
	if strings.ContainsAny(os.Getenv("PGHOST"), ",/ \t\r\n") {
		return config{}, errors.New("PGHOST должен указывать на один TCP-хост")
	}
	if port, err := strconv.ParseUint(os.Getenv("PGPORT"), 10, 16); err != nil || port == 0 {
		return config{}, errors.New("PGPORT должен быть в диапазоне 1–65535")
	}
	if os.Getenv("PGUSER") != args[0]+"_app" {
		return config{}, errors.New("PGUSER не соответствует режиму запуска")
	}

	// pgx читает параметры PG* напрямую. Не включаем пароль в строку подключения.
	db, err := pgx.ParseConfig("sslmode=disable connect_timeout=2")
	if err != nil {
		return config{}, errors.New("неверная конфигурация PostgreSQL")
	}
	probe := "SELECT EXISTS (SELECT 1 FROM shop.wallets)"
	if args[0] == "mock" {
		probe = "SELECT EXISTS (SELECT 1 FROM mock.mock_payments)"
	}
	return config{db: db, probe: probe}, nil
}
