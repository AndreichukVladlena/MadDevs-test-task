package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/stdlib"

	"maddevs.test/payments/internal/mockclient"
	"maddevs.test/payments/internal/operator"
	"maddevs.test/payments/internal/panel"
	"maddevs.test/payments/internal/reconcile"
	"maddevs.test/payments/internal/shop"
	"maddevs.test/payments/internal/shopapi"
	"maddevs.test/payments/internal/shopui"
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

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	check := tableCheck(db, cfg.probe)
	var routes http.Handler
	var workers []func(context.Context) error
	if args[0] == "mock" {
		mc, err := loadMockConfig()
		if err != nil {
			return err
		}
		op := operator.New(db, mc.webhookURL, mc.webhookSecret)
		routes = mockHandler(check, op, mc)
		workers = append(workers, op.Run)
	} else {
		sc, err := loadShopConfig()
		if err != nil {
			return err
		}
		ops, err := loadOpsConfig()
		if err != nil {
			return err
		}
		gateway := mockclient.New(sc.serviceToken)
		svc := shop.New(db, gateway)
		coordinator := reconcile.New(svc, gateway, reconcile.Config{
			DisableAutomatic: !ops.automatic, Interval: ops.interval,
			BatchSize: ops.batchSize, Parallelism: ops.parallelism, CycleTimeout: ops.cycleTimeout,
		})
		dbCheck := check
		check = func(ctx context.Context) error {
			if err := coordinator.WaitReady(ctx); err != nil {
				return err
			}
			return dbCheck(ctx)
		}
		testMode := os.Getenv("MOCK_TEST_MODE") == "true"
		routes = handlerWithUI(check, testMode, func(mux *http.ServeMux) {
			shopui.Register(mux)
			if testMode {
				panel.Register(mux, true)
			}
			shopapi.Register(mux, db, svc, sc.api)
			shopapi.RegisterOrderPayments(mux, db, svc, sc.api)
			shopapi.RegisterOps(mux, db, coordinator, ops.token)
		})
		workers = append(workers, svc.Run, coordinator.Run)
	}
	var worker sync.WaitGroup
	workerErrors := make([]error, len(workers))
	for i, run := range workers {
		worker.Go(func() {
			defer cancel()
			workerErrors[i] = run(ctx)
		})
	}
	server := &http.Server{
		Addr:              ":8080",
		Handler:           routes,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       30 * time.Second,
	}
	log.Printf("%s, HTTP %s", args[0], server.Addr)
	err = serve(ctx, server)
	cancel()
	worker.Wait()
	return errors.Join(err, errors.Join(workerErrors...))
}

func serve(ctx context.Context, server *http.Server) error {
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
	return handlerWithUI(check, false, register)
}

func handlerWithUI(check func(context.Context) error, testMode bool, register func(*http.ServeMux)) http.Handler {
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
	var routes http.Handler = mux
	if testMode {
		routes = panel.WithSessions(mux)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id [16]byte
		rand.Read(id[:])
		id[6] = id[6]&0x0f | 0x40
		id[8] = id[8]&0x3f | 0x80
		w.Header().Set("X-Request-Id", fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		routes.ServeHTTP(w, r)
	})
}
