package shop

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"maddevs.test/payments/internal/mockclient"
	"maddevs.test/payments/internal/operator"
)

func TestConcurrentDeliveries(t *testing.T) {
	f := setup(t)
	p := f.create("duplicates", 10000, 201)
	e := f.event(p, "succeeded")
	var accepted atomic.Int32
	now := time.Now()
	parallel(12, func(_ int) {
		duplicate, err := f.Accept(f.ctx, e, now, now, digest(e))
		if err != nil {
			t.Error(err)
		}
		if !duplicate {
			accepted.Add(1)
		}
	})
	if accepted.Load() != 1 {
		t.Fatal(accepted.Load())
	}
	f.accept(e, true)
	f.money(0, 0)
	copy := f.event(p, "succeeded")
	f.accept(copy, false)
	parallel(2, func(_ int) {
		if ok, err := f.process(f.ctx); err != nil || !ok {
			t.Error(ok, err)
		}
	})
	f.check(`SELECT count(*)=2 AND count(*) FILTER(WHERE result='credited')=1
		AND count(*) FILTER(WHERE result='duplicate')=1 FROM shop.inbox WHERE event_id IN ($1,$2)`, e.EventID, copy.EventID)
	f.money(10000, 1)

	raw, _ := json.Marshal(e)
	changed := sha256.Sum256(append(raw, ' '))
	if _, err := f.Accept(f.ctx, e, now, now, changed); !errors.Is(err, ErrEventConflict) {
		t.Fatal(err)
	}
	f.accept(e, true)
	f.check(`SELECT i.reason='event_conflict' AND i.topup_id=$2 AND b.processed_at IS NOT NULL
		FROM shop.issues i JOIN shop.inbox b USING(event_id) WHERE event_id=$1`, e.EventID, p.TopupID)
	if ok, err := f.diagnose(f.ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.money(10000, 1)
}

func TestFinalAndLateEvents(t *testing.T) {
	f := setup(t)
	p := f.create("rejected", 1234, 201)
	f.deliver(p, "authorized", "pending")
	f.deliver(p, "pending", "pending")
	f.deliver(p, "failed", "rejected")
	f.deliver(p, "failed", "duplicate")
	f.deliver(p, "authorized", "duplicate")
	f.check("SELECT status='rejected' FROM shop.topups WHERE id=$1", p.TopupID)
	f.money(0, 0)
	good := f.create("approved", 10000, 201)
	f.deliver(good, "succeeded", "credited")
	f.deliver(good, "authorized", "duplicate")
	f.deliver(good, "failed", "conflict")
	f.mock.lookup = func(context.Context, []string) (operator.LookupResult, error) {
		good.Status = "failed"
		return operator.LookupResult{Payments: []operator.Payment{good}}, nil
	}
	if ok, err := f.diagnose(f.ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.check(`SELECT t.status='credited' AND i.reason='final_state_conflict' AND i.resolved_at IS NULL
		FROM shop.topups t JOIN shop.issues i ON t.id=i.topup_id WHERE t.id=$1`, good.TopupID)
	f.money(10000, 1)
}

func TestIssuesCheckedIndividually(t *testing.T) {
	f := setup(t)
	p := f.create("issues", 10000, 201)
	other := f.freeWallet()
	for _, tc := range []struct {
		reason string
		change func(*operator.Payment)
	}{
		{"owner_mismatch", func(p *operator.Payment) { p.OwnerID = other }},
		{"amount_mismatch", func(p *operator.Payment) { p.AmountCents = "10100" }},
		{"currency_mismatch", func(p *operator.Payment) { p.Currency = "EUR" }},
		{"payment_mismatch", func(p *operator.Payment) { p.PaymentID = other }},
	} {
		bad := p
		tc.change(&bad)
		e := f.deliver(bad, "succeeded", "conflict")
		f.check("SELECT reason=$2 AND resolved_at IS NULL FROM shop.issues WHERE event_id=$1", e.EventID, tc.reason)
	}
	f.money(0, 0)
	f.check("SELECT balance=0 FROM shop.wallets WHERE owner_id=$1", other)
	f.mock.lookup = func(_ context.Context, ids []string) (operator.LookupResult, error) {
		if len(ids) != 1 || ids[0] != p.TopupID {
			t.Error(ids)
		}
		p.Status = "succeeded"
		return operator.LookupResult{Payments: []operator.Payment{p}}, nil
	}
	for n := 3; n >= 0; n-- {
		f.deliver(p, "succeeded", "conflict")
		if ok, err := f.diagnose(f.ctx); !ok || err != nil {
			t.Fatal(ok, err)
		}
		f.check("SELECT count(*)=$2 FROM shop.issues WHERE topup_id=$1 AND resolved_at IS NULL", p.TopupID, n)
		f.money(0, 0)
	}
	f.deliver(p, "succeeded", "credited")
	f.money(10000, 1)
}

func TestUnknownLink(t *testing.T) {
	f := setup(t)
	p := f.create("real", 10000, 201)
	p.TopupID = f.freeWallet()
	e := f.deliver(p, "succeeded", "conflict")
	var queried string
	f.mock.lookup = func(_ context.Context, ids []string) (operator.LookupResult, error) {
		queried = ids[0]
		return operator.LookupResult{Payments: []operator.Payment{p}}, nil
	}
	if ok, err := f.diagnose(f.ctx); !ok || err != nil || queried != p.TopupID {
		t.Fatal(ok, err, queried)
	}
	f.check(`SELECT topup_id IS NULL AND claimed_ref=$2 AND reason='unknown_topup'
		AND resolved_at IS NULL FROM shop.issues WHERE event_id=$1`, e.EventID, p.TopupID)
	f.money(0, 0)
}

func TestConflictingPaymentAcrossOwners(t *testing.T) {
	f := setup(t)
	a := f.create("first", 10, 201)
	f.owner = f.freeWallet()
	f.mock.create = func(_ context.Context, r operator.CreateRequest) (operator.Payment, error) {
		p := payment(r)
		p.PaymentID = a.PaymentID
		return p, nil
	}
	b := f.create("other", 10, 202)
	f.check("SELECT payment_id IS NULL AND status='pending' FROM shop.topups WHERE id=$1", b.TopupID)
	f.check("SELECT reason='payment_in_use' FROM shop.issues WHERE topup_id=$1", b.TopupID)
	if ok, err := f.diagnose(f.ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.money(0, 0)
}

func TestBalanceGuard(t *testing.T) {
	f := setup(t)
	p := f.create("blocked", 2, 201)
	f.exec("UPDATE shop.wallets SET balance=$2 WHERE owner_id=$1", f.owner, int64(math.MaxInt64-1))
	f.deliver(p, "succeeded", "conflict")
	f.money(math.MaxInt64-1, 0)
	if ok, err := f.diagnose(f.ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.check("SELECT reason='balance_limit_exceeded' FROM shop.issues WHERE topup_id=$1", p.TopupID)
}

func TestDiagnosticDoesNotBlockAnotherPayment(t *testing.T) {
	f := setup(t)
	bad := f.create("slow", 10000, 201)
	good := f.create("normal", 10000, 201)
	started := make(chan struct{})
	f.mock.lookup = func(ctx context.Context, _ []string) (operator.LookupResult, error) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-ctx.Done()
		return operator.LookupResult{}, ctx.Err()
	}
	stop := f.run()
	bad.AmountCents = "10100"
	f.accept(f.event(bad, "succeeded"), false)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("нет диагностики")
	}
	f.accept(f.event(good, "succeeded"), false)
	f.wait("SELECT status='credited' FROM shop.topups WHERE id=$1", good.TopupID)
	stop()
	f.money(10000, 1)
	// Перезапуск после остановки в середине запроса.
	f.Shop = New(f.db, &gateway{})
	if ok, err := f.diagnose(f.ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
}

func TestDiagnosticRetryBudget(t *testing.T) {
	f := setup(t)
	p := f.create("retry", 10000, 201)
	bad := p
	bad.Currency = "EUR"
	f.deliver(bad, "succeeded", "conflict")
	calls := 0
	f.mock.lookup = func(context.Context, []string) (operator.LookupResult, error) {
		calls++
		if calls == 2 {
			return operator.LookupResult{}, nil
		}
		return operator.LookupResult{}, context.DeadlineExceeded
	}
	if ok, err := f.diagnose(f.ctx); !ok || err != nil || calls != 3 {
		t.Fatal(ok, err, calls)
	}
	f.check(`SELECT next_try_at>now()+interval '28 seconds' AND resolved_at IS NULL
		FROM shop.issues WHERE topup_id=$1`, p.TopupID)
	if ok, err := f.diagnose(f.ctx); ok || err != nil || calls != 3 {
		t.Fatal(ok, err, calls)
	}
	f.money(0, 0)
	f.exec("UPDATE shop.issues SET next_try_at=now() WHERE topup_id=$1", p.TopupID)
	f.mock.lookup = func(context.Context, []string) (operator.LookupResult, error) {
		p.Status = "succeeded"
		return operator.LookupResult{Payments: []operator.Payment{p}}, nil
	}
	f.Shop = New(f.db, f.mock)
	if ok, err := f.diagnose(f.ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.check("SELECT resolved_at IS NOT NULL FROM shop.issues WHERE topup_id=$1", p.TopupID)
	f.money(0, 0)
}

func TestRetryDelays(t *testing.T) {
	for attempt := 1; attempt <= 9; attempt++ {
		delay := retryDelay(attempt)
		switch attempt % 3 {
		case 1:
			if delay < 200*time.Millisecond || delay > 220*time.Millisecond {
				t.Error(delay)
			}
		case 2:
			if delay < 400*time.Millisecond || delay > 440*time.Millisecond {
				t.Error(delay)
			}
		case 0:
			if delay != 30*time.Second {
				t.Error(delay)
			}
		}
	}
}

func TestDiagnosticHTTPPolicy(t *testing.T) {
	f := setup(t)
	p := f.create("limited", 10000, 201)
	bad := p
	bad.Currency = "EUR"
	f.deliver(bad, "succeeded", "conflict")
	calls := 0
	seconds := int64(60)
	f.mock.lookup = func(context.Context, []string) (operator.LookupResult, error) {
		calls++
		return operator.LookupResult{}, &mockclient.HTTPError{StatusCode: 429, RetryAfterSeconds: &seconds}
	}
	if ok, err := f.diagnose(f.ctx); !ok || err != nil || calls != 1 {
		t.Fatalf("429: work=%v err=%v calls=%d", ok, err, calls)
	}
	f.check("SELECT next_try_at>now()+interval '55 seconds' FROM shop.issues WHERE topup_id=$1", p.TopupID)
	f.Shop = New(f.db, f.mock)
	f.deliver(bad, "succeeded", "conflict")
	if ok, err := f.diagnose(f.ctx); ok || err != nil || calls != 1 {
		t.Fatal("диагностика обошла Retry-After после рестарта", ok, err, calls)
	}
	f.exec("UPDATE shop.issues SET next_try_at=now(), retry_after_at=NULL WHERE topup_id=$1", p.TopupID)
	f.mock.lookup = func(context.Context, []string) (operator.LookupResult, error) {
		calls++
		return operator.LookupResult{}, &mockclient.HTTPError{StatusCode: 403}
	}
	for i := 0; i < 2; i++ {
		if ok, err := f.diagnose(f.ctx); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if calls != 3 {
		t.Fatal("повтор постоянной ошибки", calls)
	}
	f.check("SELECT count(*)=2 FROM shop.issues WHERE topup_id=$1 AND resolved_at IS NULL AND next_try_at IS NULL", p.TopupID)
	f.money(0, 0)
}
