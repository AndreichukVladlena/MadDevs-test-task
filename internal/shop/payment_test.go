package shop

import (
	"errors"
	"os"
	"testing"
	"time"
)

func paymentSetup(t *testing.T) *fixture {
	t.Helper()
	if os.Getenv("PAYMENT_TEST_DB") != "1" {
		t.Skip("отдельный стенд запускает sh scripts/test-payment-storage.sh")
	}
	return setup(t)
}

func (f *fixture) orders() (a, b string) {
	f.t.Helper()
	err := f.db.QueryRow(`
		SELECT min(id::text), max(id::text) FROM shop.orders
		WHERE owner_id=$1 AND price=8000 AND status='unpaid' HAVING count(*)=2`, f.owner).Scan(&a, &b)
	if err != nil {
		f.t.Fatal(err)
	}
	return a, b
}

func (f *fixture) fund(cents int64) {
	f.t.Helper()
	f.deliver(f.create("fund", cents, 201), "succeeded", "credited")
	f.money(cents, 1)
}

func (f *fixture) pay(order, key, outcome string) PaymentResult {
	f.t.Helper()
	r, err := f.PayOrder(f.ctx, f.owner, order, key)
	if err != nil || r.AttemptID == "" || r.OrderID != order || r.Outcome != outcome {
		f.t.Fatalf("ожидался %s, получено %+v, %v", outcome, r, err)
	}
	f.check(`SELECT key=$3 AND outcome=$4 AND order_id=$5 FROM shop.attempts
		WHERE owner_id=$1 AND id=$2`, f.owner, r.AttemptID, key, outcome, order)
	if outcome == "paid" {
		if r.AmountCents != 8000 || r.MovementID == "" {
			f.t.Fatal(r)
		}
		f.check(`SELECT l.delta=-8000 AND l.source='order' AND o.status='paid'
			FROM shop.ledger l JOIN shop.orders o ON o.id=l.order_id
			WHERE l.owner_id=$1 AND l.id=$2 AND l.order_id=$3 AND l.attempt_id=$4`,
			f.owner, r.MovementID, order, r.AttemptID)
	} else if r.AmountCents != 0 || r.MovementID != "" {
		f.t.Fatal(r)
	}
	return r
}

// Пока третья транзакция держит кошелёк, обе команды должны дойти до блокировки в PostgreSQL.
func (f *fixture) racePayments(orders, keys [2]string, otherOutcome string) {
	f.t.Helper()
	tx, err := f.db.BeginTx(f.ctx, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := lockWallet(f.ctx, tx, f.owner); err != nil {
		f.t.Fatal(err)
	}
	var results [2]PaymentResult
	var errs [2]error
	var started, finished [2]time.Time
	done := make(chan struct{})
	go func() {
		defer close(done)
		parallel(2, func(i int) {
			started[i] = time.Now()
			results[i], errs[i] = f.PayOrder(f.ctx, f.owner, orders[i], keys[i])
			finished[i] = time.Now()
		})
	}()
	f.wait(`SELECT count(*)=2 FROM pg_stat_activity
		WHERE usename=current_user AND state='active' AND wait_event_type='Lock'`)
	if err := tx.Rollback(); err != nil {
		f.t.Fatal(err)
	}
	<-done
	for i, r := range results {
		f.t.Logf("заказ %s, ключ %s, %s — %s, результат %+v", orders[i], keys[i],
			started[i].Format(time.RFC3339Nano), finished[i].Format(time.RFC3339Nano), r)
		if errs[i] != nil {
			f.t.Fatal(errs[i])
		}
	}
	winner := 0
	if results[0].Outcome != "paid" {
		winner = 1
	}
	if results[winner].Outcome != "paid" || results[1-winner].Outcome != otherOutcome {
		f.t.Fatal(results)
	}
	for i, r := range results {
		if again := f.pay(orders[i], keys[i], r.Outcome); again != r {
			f.t.Fatal(r, again)
		}
	}
	if keys[0] == keys[1] {
		if results[0] != results[1] {
			f.t.Fatal(results)
		}
		f.check("SELECT count(*)=1 FROM shop.attempts WHERE owner_id=$1", f.owner)
	} else {
		f.check("SELECT count(*)=2 FROM shop.attempts WHERE owner_id=$1", f.owner)
	}
	f.check(`SELECT count(*)=2 AND bool_and((status='paid')=(id=$2))
		FROM shop.orders WHERE owner_id=$1`, f.owner, orders[winner])
}

func TestPaymentStorageDifferentOrders(t *testing.T) {
	f := paymentSetup(t)
	a, b := f.orders()
	f.fund(10000)
	f.racePayments([2]string{a, b}, [2]string{"a", "b"}, "insufficient")
	f.money(2000, 2)
	f.check("SELECT delta=10000 FROM shop.ledger WHERE owner_id=$1 AND source='webhook'", f.owner)
}

func TestPaymentStorageSameOrder(t *testing.T) {
	f := paymentSetup(t)
	a, b := f.orders()
	f.fund(16000)
	f.racePayments([2]string{a, a}, [2]string{"a", "b"}, "already_paid")
	f.money(8000, 2)
	f.pay(b, "exact", "paid")
	f.money(0, 3)
	f.pay(a, "empty", "already_paid")
	f.money(0, 3)
}

func TestPaymentStorageSameKey(t *testing.T) {
	f := paymentSetup(t)
	a, _ := f.orders()
	f.fund(10000)
	f.racePayments([2]string{a, a}, [2]string{"same", "same"}, "paid")
	f.money(2000, 2)
}

func TestPaymentStorageAccessAndConflict(t *testing.T) {
	f := paymentSetup(t)
	a, b := f.orders()
	f.fund(10000)
	other := paymentSetup(t)
	foreign, _ := other.orders()
	other.fund(10000)
	// У пополнения и оплаты независимые ключи.
	f.pay(a, "fund", "paid")
	for _, tc := range []struct {
		order, key string
		want       error
	}{
		{b, "fund", ErrKeyConflict},
		{foreign, "fund", ErrOrderNotFound},
		{foreign, "new", ErrOrderNotFound},
		{"eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee", "fund", ErrOrderNotFound},
	} {
		got, err := f.PayOrder(f.ctx, f.owner, tc.order, tc.key)
		if !errors.Is(err, tc.want) || got != (PaymentResult{}) {
			t.Fatal(tc, got, err)
		}
	}
	f.money(2000, 2)
	f.check("SELECT count(*)=1 FROM shop.attempts WHERE owner_id=$1", f.owner)
	f.check("SELECT status='unpaid' FROM shop.orders WHERE id=$1", b)
	other.money(10000, 1)
	other.check("SELECT count(*)=0 FROM shop.attempts WHERE owner_id=$1", other.owner)
	other.check("SELECT bool_and(status='unpaid') FROM shop.orders WHERE owner_id=$1", other.owner)
	other.pay(foreign, "fund", "paid")
	other.money(2000, 2)
}

func TestPaymentStorageRollback(t *testing.T) {
	f := paymentSetup(t)
	a, _ := f.orders()
	f.fund(10000)
	fault := &failingConnector{failSQL: "UPDATE shop.orders"}
	broken := f.fail(fault)
	for key, service := range map[string]*Shop{"interrupted": broken, "skip-status": f.Shop} {
		got, err := service.PayOrder(f.ctx, f.owner, a, key)
		if err == nil || got != (PaymentResult{}) {
			t.Fatal(key, got, err)
		}
		f.money(10000, 1)
		f.check("SELECT status='unpaid' FROM shop.orders WHERE id=$1", a)
		f.check("SELECT count(*)=0 FROM shop.attempts WHERE owner_id=$1", f.owner)
	}
	if fault.hits.Load() != 1 {
		t.Fatal("не воспроизведён сбой записи статуса")
	}
	f.pay(a, "interrupted", "paid")
	f.money(2000, 2)
}

func TestPaymentStorageLostResponses(t *testing.T) {
	for _, outcome := range []string{"paid", "insufficient"} {
		f := paymentSetup(t)
		a, _ := f.orders()
		if outcome == "paid" {
			f.fund(10000)
		}
		fault := &failingConnector{loseCommit: true}
		key := "lost-" + outcome
		got, err := f.fail(fault).PayOrder(f.ctx, f.owner, a, key)
		if err == nil || got != (PaymentResult{}) || fault.hits.Load() != 1 {
			t.Fatal(outcome, got, err)
		}
		f.check("SELECT outcome=$3 FROM shop.attempts WHERE owner_id=$1 AND key=$2", f.owner, key, outcome)
		if outcome == "insufficient" {
			f.money(0, 0)
			f.fund(10000)
		} else {
			f.money(2000, 2)
		}
	}
}

// Скрипт запускает эту проверку отдельным процессом на том же томе.
func TestPaymentAfterRestart(t *testing.T) {
	f := paymentSetup(t)
	for _, outcome := range []string{"paid", "insufficient"} {
		key := "lost-" + outcome
		var saved PaymentResult
		err := f.db.QueryRow(`
			SELECT a.owner_id::text, a.order_id::text, a.id::text, a.outcome,
			       coalesce(l.id::text,''), coalesce(-l.delta,0)
			FROM shop.attempts a LEFT JOIN shop.ledger l ON l.attempt_id=a.id
			WHERE a.key=$1`, key).Scan(&f.owner, &saved.OrderID, &saved.AttemptID,
			&saved.Outcome, &saved.MovementID, &saved.AmountCents)
		if err != nil {
			t.Fatal(err)
		}
		if outcome == "paid" {
			f.check("SELECT price=1234 FROM shop.orders WHERE id=$1", saved.OrderID)
		}
		if again := f.pay(saved.OrderID, key, outcome); again != saved {
			t.Fatal(saved, again)
		}
		f.check("SELECT count(*)=1 FROM shop.attempts WHERE owner_id=$1", f.owner)
		if outcome == "insufficient" {
			f.money(10000, 1)
			f.check("SELECT status='unpaid' FROM shop.orders WHERE id=$1", saved.OrderID)
			f.pay(saved.OrderID, "new", "paid")
			if again := f.pay(saved.OrderID, key, outcome); again != saved {
				t.Fatal(saved, again)
			}
		}
		f.money(2000, 2)
		if outcome == "paid" {
			// Для второго заказа действует уже новая цена.
			var other string
			if err := f.db.QueryRow("SELECT id::text FROM shop.orders WHERE owner_id=$1 AND status='unpaid'", f.owner).Scan(&other); err != nil {
				t.Fatal(err)
			}
			got, err := f.PayOrder(f.ctx, f.owner, other, "repriced")
			if err != nil || got.Outcome != "paid" || got.AmountCents != 1234 {
				t.Fatal(got, err)
			}
			f.check("SELECT delta=-1234 FROM shop.ledger WHERE id=$1 AND order_id=$2", got.MovementID, other)
			f.money(766, 3)
		}
	}
}
