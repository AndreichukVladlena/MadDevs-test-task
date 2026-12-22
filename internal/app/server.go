package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
)

const httpWriteTimeout = 5 * time.Second

func Run(ctx context.Context, args []string) error {
	cfg, err := loadConfig(args)
	if err != nil {
		return err
	}
	db := stdlib.OpenDB(*cfg.db)
	defer db.Close()
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(5 * time.Minute)
	db.SetConnMaxLifetime(30 * time.Minute)

	server := &http.Server{
		Addr:              ":8080",
		Handler:           handler(tableCheck(db, cfg.probe)),
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       30 * time.Second,
	}
	log.Printf("%s, HTTP %s", args[0], server.Addr)
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			server.Close()
			return err
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func tableCheck(db *sql.DB, query string) func(context.Context) error {
	return func(ctx context.Context) error {
		// Пустая таблица тоже доступна. Проверяем только успешность чтения.
		var exists bool
		return db.QueryRowContext(ctx, query).Scan(&exists)
	}
}

func handler(check func(context.Context) error) http.Handler {
	return handlerWithRoutes(check, nil)
}

func handlerWithRoutes(check func(context.Context) error, register func(*http.ServeMux)) http.Handler {
	mux := http.NewServeMux()
	if register != nil {
		register(mux)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintln(w, `{"error":{"code":"not_found","retryable":false}}`)
	})
	// Более точный шаблон GET также обслуживает HEAD. Остальные методы получают JSON.
	handleGET := func(path string, fn http.HandlerFunc) {
		mux.HandleFunc("GET "+path, fn)
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			fmt.Fprintln(w, `{"error":{"code":"method_not_allowed","retryable":false}}`)
		})
	}
	handleGET("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, `{"status":"ok"}`)
	})
	handleGET("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := check(ctx); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintln(w, `{"error":{"code":"temporarily_unavailable","retryable":true}}`)
			return
		}
		fmt.Fprintln(w, `{"status":"ready"}`)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id [16]byte
		rand.Read(id[:])
		id[6] = id[6]&0x0f | 0x40
		id[8] = id[8]&0x3f | 0x80
		w.Header().Set("X-Request-Id", fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}
