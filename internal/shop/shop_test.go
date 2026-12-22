package shop

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"maddevs.test/payments/internal/operator"
)

type gateway struct {
	create func(context.Context, operator.CreateRequest) (operator.Payment, error)
	lookup func(context.Context, []string) (operator.LookupResult, error)
}

func (g *gateway) Create(ctx context.Context, r operator.CreateRequest) (operator.Payment, error) {
	if g.create != nil {
		return g.create(ctx, r)
	}
	return payment(r), nil
}

func (g *gateway) Lookup(ctx context.Context, ids []string) (operator.LookupResult, error) {
	if g.lookup != nil {
		return g.lookup(ctx, ids)
	}
	return operator.LookupResult{Absent: ids}, nil
}

func payment(r operator.CreateRequest) operator.Payment {
	return operator.Payment{
		PaymentID: externalID(r.TopupID), TopupID: r.TopupID, OwnerID: r.OwnerID,
		AmountCents: r.AmountCents, Currency: r.Currency, Status: "pending", UpdatedAt: time.Now().UTC(),
	}
}

// Детерминированный UUID для повторов. Внешний и локальный ID различны.
func externalID(id string) string {
	const digits = "0123456789abcdef"
	for i := range digits {
		if id[0] == digits[i] {
			return string(digits[i^8]) + id[1:]
		}
	}
	panic("ожидается UUID")
}

type fixture struct {
	*Shop
	t     *testing.T
	ctx   context.Context
	owner string
	mock  *gateway
}

func setup(t *testing.T) *fixture {
	t.Helper()
	if os.Getenv("SHOP_TEST_DB") != "1" {
		t.Skip("отдельный стенд запускает sh scripts/test-shop-transactions.sh")
	}
	cfg, err := pgx.ParseConfig("")
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	mock := &gateway{}
	f := &fixture{Shop: New(db, mock), t: t, ctx: t.Context(), mock: mock}
	f.check("SELECT current_user='shop_app'")
	f.owner = f.freeWallet()
	return f
}

func (f *fixture) freeWallet() string {
	var id string
	if err := f.db.QueryRow(`SELECT owner_id::text FROM shop.wallets w
		WHERE balance=0 AND NOT EXISTS(SELECT FROM shop.topups WHERE owner_id=w.owner_id) LIMIT 1`).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fixture) check(query string, args ...any) {
	f.t.Helper()
	var ok bool
	if err := f.db.QueryRow(query, args...).Scan(&ok); err != nil || !ok {
		f.t.Fatalf("проверка %s %v: %v", query, args, err)
	}
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Exec(query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) create(key string, amount int64, want int) operator.Payment {
	f.t.Helper()
	id, code, err := f.CreateTopup(f.ctx, f.owner, key, amount, "USD")
	if err != nil || code != want || id == "" {
		f.t.Fatalf("create %s: %s %d %v", key, id, code, err)
	}
	return payment(operator.CreateRequest{TopupID: id, OwnerID: f.owner, AmountCents: fmt.Sprint(amount), Currency: "USD"})
}

func (f *fixture) event(p operator.Payment, status string) Delivery {
	p.Status = status
	var id string
	if err := f.db.QueryRow("SELECT gen_random_uuid()::text").Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return Delivery{EventID: id, OccurredAt: p.UpdatedAt, Payment: p}
}

func digest(e Delivery) [32]byte {
	raw, _ := json.Marshal(e)
	return sha256.Sum256(raw)
}

func (f *fixture) accept(e Delivery, duplicate bool) {
	f.t.Helper()
	now := time.Now()
	got, err := f.Accept(f.ctx, e, now, now, digest(e))
	if err != nil || got != duplicate {
		f.t.Fatalf("accept: duplicate=%t err=%v", got, err)
	}
}

func (f *fixture) deliver(p operator.Payment, status, result string) Delivery {
	f.t.Helper()
	e := f.event(p, status)
	f.accept(e, false)
	if worked, err := f.process(f.ctx); err != nil || !worked {
		f.t.Fatalf("process: %t %v", worked, err)
	}
	f.check("SELECT result=$2 AND processed_at IS NOT NULL FROM shop.inbox WHERE event_id=$1", e.EventID, result)
	return e
}

func (f *fixture) money(balance int64, n int) {
	f.t.Helper()
	f.check(`SELECT balance=$2 AND (SELECT count(*) FROM shop.ledger WHERE owner_id=$1)=$3
		FROM shop.wallets WHERE owner_id=$1`, f.owner, balance, n)
}

func (f *fixture) run() func() {
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				f.t.Error(err)
			}
		case <-time.After(2 * time.Second):
			f.t.Error("Run не остановился")
		}
	})
	f.t.Cleanup(stop)
	return stop
}

func (f *fixture) wait(query string, args ...any) {
	f.t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var ok bool
		if err := f.db.QueryRow(query, args...).Scan(&ok); err == nil && ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.check(query, args...)
}

func parallel(n int, fn func(int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { <-start; fn(i) })
	}
	close(start)
	wg.Wait()
}
