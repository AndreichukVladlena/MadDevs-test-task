package shop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"testing"

	"maddevs.test/payments/internal/operator"
)

func TestAmountAndOwner(t *testing.T) {
	f := setup(t)
	var calls int
	f.mock.create = func(_ context.Context, r operator.CreateRequest) (operator.Payment, error) {
		calls++
		return payment(r), nil
	}
	for _, n := range []int64{math.MinInt64, -1, 0, 100000001, math.MaxInt64} {
		if _, _, err := f.CreateTopup(f.ctx, f.owner, "amount", n, "USD"); !errors.Is(err, ErrInvalidAmount) {
			t.Fatal(n, err)
		}
	}
	if _, _, err := f.CreateTopup(f.ctx, f.owner, "amount", 1, "EUR"); !errors.Is(err, ErrInvalidCurrency) {
		t.Fatal(err)
	}
	f.check("SELECT count(*)=0 FROM shop.topups WHERE owner_id=$1", f.owner)
	p := f.create("amount", 1, 201)
	for _, tc := range []struct {
		amount   int64
		currency string
	}{{2, "USD"}, {1, "EUR"}} {
		if _, _, err := f.CreateTopup(f.ctx, f.owner, "amount", tc.amount, tc.currency); !errors.Is(err, ErrKeyConflict) {
			t.Fatal(err)
		}
	}
	other := f.freeWallet()
	id, code, err := f.CreateTopup(f.ctx, other, "amount", 100000000, "USD")
	if err != nil || code != 201 || id == p.TopupID || calls != 2 {
		t.Fatal(err, code, calls)
	}
	f.check("SELECT owner_id=$2 AND amount=100000000 FROM shop.topups WHERE id=$1", id, other)
}

func TestPendingLimit(t *testing.T) {
	f := setup(t)
	var calls atomic.Int32
	f.mock.create = func(_ context.Context, r operator.CreateRequest) (operator.Payment, error) {
		calls.Add(1)
		return payment(r), nil
	}
	f.exec("UPDATE shop.wallets SET balance=$2 WHERE owner_id=$1", f.owner, int64(math.MaxInt64-2))
	var key string
	parallel(8, func(i int) {
		k := fmt.Sprint(i)
		_, code, err := f.CreateTopup(f.ctx, f.owner, k, 2, "USD")
		if err == nil && code == 201 {
			key = k
			return
		}
		if !errors.Is(err, ErrBalanceLimit) {
			t.Error(code, err)
		}
	})
	if _, _, err := f.CreateTopup(f.ctx, f.owner, "excess", 1, "USD"); !errors.Is(err, ErrBalanceLimit) {
		t.Fatal(err)
	}
	p := f.create(key, 2, 200)
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	f.deliver(p, "succeeded", "credited")
	f.money(math.MaxInt64, 1)
}

func TestLostResponseParallelRetry(t *testing.T) {
	f := setup(t)
	var saved operator.Payment
	var creates atomic.Int32
	f.mock.create = func(ctx context.Context, r operator.CreateRequest) (operator.Payment, error) {
		if creates.Add(1) > 1 {
			t.Error("повторное создание")
			return operator.Payment{}, context.DeadlineExceeded
		}
		// Другому соединению уже видна попытка и свободен кошелёк.
		var id string
		if err := f.db.QueryRowContext(ctx, `
			SELECT t.id::text FROM shop.wallets w JOIN shop.topups t USING(owner_id)
			WHERE t.id=$1 AND t.payment_id IS NULL AND t.status='pending' FOR UPDATE NOWAIT`, r.TopupID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		saved = payment(r)
		saved.Status = "succeeded"
		return operator.Payment{}, context.DeadlineExceeded
	}
	p := f.create("lost", 10000, 202)
	f.mock.lookup = func(_ context.Context, ids []string) (operator.LookupResult, error) {
		if len(ids) != 1 || ids[0] != saved.TopupID {
			t.Error(ids)
		}
		return operator.LookupResult{Payments: []operator.Payment{saved}}, nil
	}
	f.Shop = New(f.db, f.mock)
	parallel(8, func(_ int) {
		id, code, err := f.CreateTopup(f.ctx, f.owner, "lost", 10000, "USD")
		if err != nil || id != p.TopupID || code != 200 {
			t.Error(id, code, err)
		}
	})
	f.money(0, 0)
	f.check("SELECT count(*)=1 AND bool_and(payment_id=$2 AND status='pending') FROM shop.topups WHERE owner_id=$1", f.owner, saved.PaymentID)
	f.deliver(p, "succeeded", "credited")
	f.mock.create = nil
	other := f.create("second", 10000, 201)
	f.deliver(other, "succeeded", "credited")
	f.money(20000, 2)
}

func TestExplicitAbsentOnly(t *testing.T) {
	f := setup(t)
	var first operator.CreateRequest
	var calls int
	f.mock.create = func(_ context.Context, r operator.CreateRequest) (operator.Payment, error) {
		calls++
		if calls == 1 {
			first = r
			return operator.Payment{}, context.DeadlineExceeded
		}
		if r != first {
			t.Fatal("изменились параметры")
		}
		p := payment(r)
		p.Status = "succeeded"
		return p, nil
	}
	p := f.create("resume", 1230, 202)
	f.mock.lookup = func(context.Context, []string) (operator.LookupResult, error) { return operator.LookupResult{}, nil }
	f.create("resume", 1230, 202)
	if calls != 1 {
		t.Fatal("пропуск принят за absent")
	}
	f.mock.lookup = nil
	f.create("resume", 1230, 200)
	if calls != 2 {
		t.Fatal(calls)
	}
	f.money(0, 0)
	f.deliver(p, "succeeded", "credited")
}

func TestEarlyWebhook(t *testing.T) {
	f := setup(t)
	f.mock.create = func(_ context.Context, r operator.CreateRequest) (operator.Payment, error) {
		p := payment(r)
		f.deliver(p, "succeeded", "credited")
		return p, nil
	}
	p := f.create("early", 10000, 201)
	f.check(`SELECT t.status='credited' AND l.source='webhook' AND l.payment_id=t.payment_id
		FROM shop.topups t JOIN shop.ledger l ON t.id=l.topup_id WHERE t.id=$1`, p.TopupID)
	f.money(10000, 1)
}

func TestAbsentRecheckedUnderLock(t *testing.T) {
	f := setup(t)
	calls := 0
	f.mock.create = func(context.Context, operator.CreateRequest) (operator.Payment, error) {
		calls++
		return operator.Payment{}, context.DeadlineExceeded
	}
	p := f.create("race", 10000, 202)
	f.mock.lookup = func(_ context.Context, ids []string) (operator.LookupResult, error) {
		f.deliver(p, "succeeded", "credited")
		return operator.LookupResult{Absent: ids}, nil
	}
	f.create("race", 10000, 200)
	if calls != 1 {
		t.Fatal(calls)
	}
	f.money(10000, 1)
}

func TestAmbiguousLookupBlocksResume(t *testing.T) {
	f := setup(t)
	calls := 0
	f.mock.create = func(context.Context, operator.CreateRequest) (operator.Payment, error) {
		calls++
		return operator.Payment{}, context.DeadlineExceeded
	}
	p := f.create("conflict", 10000, 202)
	f.mock.lookup = func(_ context.Context, ids []string) (operator.LookupResult, error) {
		return operator.LookupResult{Payments: []operator.Payment{p}, Absent: ids}, nil
	}
	f.create("conflict", 10000, 202)
	f.mock.lookup = nil
	f.create("conflict", 10000, 202)
	if calls != 1 {
		t.Fatal(calls)
	}
	if ok, err := f.diagnose(f.ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.check("SELECT reason='ambiguous_lookup' AND resolved_at IS NULL FROM shop.issues WHERE topup_id=$1", p.TopupID)
}

func TestConcurrentFirstCreate(t *testing.T) {
	f := setup(t)
	const n = 10
	// До ответов создания параллельные поиски могут вернуть absent.
	// На стороне Gateway все попытки с той же ссылкой дают один платёж.
	var ids [n]string
	var fresh atomic.Int32
	parallel(n, func(i int) {
		id, code, err := f.CreateTopup(f.ctx, f.owner, "one", 1230, "USD")
		if err != nil || id == "" || (code != 201 && code != 200) {
			t.Error(id, code, err)
		}
		if code == 201 {
			fresh.Add(1)
		}
		ids[i] = id
	})
	for _, id := range ids {
		if id != ids[0] {
			t.Fatal(ids)
		}
	}
	if fresh.Load() != 1 {
		t.Fatal(fresh.Load())
	}
	f.check("SELECT count(*)=1 AND bool_and(payment_id=$2) FROM shop.topups WHERE owner_id=$1", f.owner, externalID(ids[0]))
}

func TestExternalIDRace(t *testing.T) {
	f := setup(t)
	f.mock.create = func(context.Context, operator.CreateRequest) (operator.Payment, error) {
		return operator.Payment{}, context.DeadlineExceeded
	}
	a := f.create("a", 10000, 202)
	f.owner = f.freeWallet()
	b := f.create("b", 10000, 202)
	b.PaymentID = a.PaymentID
	f.accept(f.event(a, "succeeded"), false)
	f.accept(f.event(b, "succeeded"), false)
	parallel(2, func(_ int) {
		if ok, err := f.process(f.ctx); err != nil || !ok {
			t.Error(ok, err)
		}
	})
	f.check(`SELECT count(*)=1 AND sum(delta)=10000 FROM shop.ledger WHERE payment_id=$1`, a.PaymentID)
	f.check(`SELECT sum(balance)=10000 FROM shop.wallets WHERE owner_id IN ($1,$2)`, a.OwnerID, b.OwnerID)
	f.check(`SELECT count(*)=1 FROM shop.issues i JOIN shop.topups t ON t.id=i.topup_id
		WHERE i.payment_id=$1 AND i.reason='payment_in_use' AND t.status='pending' AND t.payment_id IS NULL`, a.PaymentID)
	if ok, err := f.diagnose(f.ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
}
