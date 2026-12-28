package shop

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"maddevs.test/payments/internal/operator"
)

func reconcileFixture(t *testing.T) *fixture {
	t.Helper()
	if os.Getenv("RECONCILE_TEST_DB") != "1" {
		t.Skip("отдельный стенд запускает sh scripts/test-reconcile-storage.sh")
	}
	return setup(t)
}

func mustRun(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func startRun(t *testing.T, s *Shop) (string, RunSession) {
	t.Helper()
	id, r, err := s.BeginRun(t.Context(), "manual")
	if err != nil || r == nil || id == "" {
		t.Fatalf("ожидался владелец, id=%s err=%v", id, err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return id, r
}

func (f *fixture) checkRun(id, status string, interrupted bool, reason string, planned, checked, problem, todo, recovered int) {
	f.t.Helper()
	f.check(`SELECT status=$2 AND interrupted=$3 AND coalesce(reason,'')=$4 AND finished_at IS NOT NULL
		AND (SELECT count(*)=$5 AND count(*) FILTER(WHERE result='checked' AND checked_at IS NOT NULL)=$6
			AND count(*) FILTER(WHERE result='problem')=$7 AND count(*) FILTER(WHERE result='todo')=$8
			FROM shop.run_items WHERE run_id=$1)
		AND (SELECT count(*)=$9 FROM shop.ledger WHERE source='reconciliation' AND run_id=$1 AND delta>0)
		FROM shop.runs WHERE id=$1`, id, status, interrupted, reason, planned, checked, problem, todo, recovered)
}

func TestReconcileStorageAC18Exhausted(t *testing.T)  { checkAC18(t, 2, false) }
func TestReconcileStorageAC18FirstBatch(t *testing.T) { checkAC18(t, 2, true) }
func TestReconcileStorageAC18LastCommit(t *testing.T) { checkAC18(t, 5, true) }

func checkAC18(t *testing.T, checked int, crash bool) {
	f := reconcileFixture(t)
	payments := make([]operator.Payment, 5)
	for i := range payments {
		payments[i] = f.create(fmt.Sprint(i), 1000, 201)
		payments[i].Status = "succeeded"
	}
	first, r := startRun(t, f.Shop)
	batch := func(r RunSession, after int, want []int, problem bool) {
		t.Helper()
		items, err := r.Next(f.ctx, int64(after), 2)
		mustRun(t, err)
		if len(items) != len(want) {
			t.Fatalf("позиции %v, ожидались %v", items, want)
		}
		for i, item := range items {
			p := payments[want[i]]
			if item.Position != int64(after+i+1) || item.TopupID != p.TopupID {
				t.Fatal(item, p.TopupID)
			}
			out := RunResult{Payment: &p}
			if problem {
				out = RunResult{Problem: "timeout"}
			}
			mustRun(t, r.Record(f.ctx, item.TopupID, out))
			mustRun(t, r.Record(f.ctx, item.TopupID, RunResult{Problem: "late"}))
		}
	}
	batch(r, 0, []int{0, 1}, false)
	status, reason, problems := "partial", "interrupted", 0
	if !crash {
		problems, reason = 2, "timeout"
		batch(r, 2, []int{2, 3}, true)
		mustRun(t, r.Finish(f.ctx, reason))
	} else if checked == 5 {
		batch(r, 2, []int{2, 3}, false)
		batch(r, 4, []int{4}, false)
		status = "success"
	}
	f.money(int64(checked*1000), checked)
	mustRun(t, r.Close())
	f.Shop = New(f.db, f.mock)
	mustRun(t, f.RecoverRuns(f.ctx))
	mustRun(t, f.RecoverRuns(f.ctx))
	f.check("SELECT count(*)=1 FROM shop.runs")
	checkFirst := func() { f.checkRun(first, status, crash, reason, 5, checked, problems, 5-checked-problems, checked) }
	checkFirst()
	second, r := startRun(t, f.Shop)
	if checked == 2 {
		if crash {
			batch(r, 0, []int{2, 3}, false)
			batch(r, 2, []int{4}, false)
		} else {
			batch(r, 0, []int{4, 2}, false)
			batch(r, 2, []int{3}, false)
		}
	}
	batch(r, 5-checked, nil, false)
	mustRun(t, r.Finish(f.ctx, ""))
	mustRun(t, r.Close())
	f.checkRun(second, "success", false, "", 5-checked, 5-checked, 0, 0, 5-checked)
	third, r := startRun(t, f.Shop)
	batch(r, 0, nil, false)
	mustRun(t, r.Finish(f.ctx, ""))
	f.checkRun(third, "success", false, "", 0, 0, 0, 0, 0)
	f.money(5000, 5)
	checkFirst()
	for _, p := range payments[:checked] {
		f.check("SELECT run_id=$2 AND delta=1000 FROM shop.ledger WHERE topup_id=$1", p.TopupID, first)
	}
}

func TestReconcileStorageJoin(t *testing.T) {
	f := reconcileFixture(t)
	for i := range 5 {
		f.create(fmt.Sprint(i), 1000, 201)
	}
	stale, old := startRun(t, f.Shop)
	mustRun(t, old.Close())
	f.db.SetMaxOpenConns(6)
	const n = 16
	var ids [n]string
	var sessions [n]RunSession
	var errs [n]error
	parallel(n, func(i int) {
		ids[i], sessions[i], errs[i] = f.BeginRun(f.ctx, []string{"timer", "manual", "startup"}[i%3])
	})
	var owner RunSession
	for i, r := range sessions {
		if errs[i] != nil || ids[i] != ids[0] || ids[i] == stale {
			t.Fatal(i, ids, errs)
		}
		if r != nil {
			defer r.Close()
			if owner != nil {
				t.Fatal("два владельца")
			}
			owner = r
		}
	}
	if owner == nil {
		t.Fatal("нет владельца")
	}
	mustRun(t, f.RecoverRuns(f.ctx))
	f.checkRun(stale, "error", true, "interrupted", 5, 0, 0, 5, 0)
	id, joined, err := f.BeginRun(f.ctx, "manual")
	if err != nil || id != ids[0] || joined != nil {
		t.Fatal(id, joined, err)
	}
	f.check("SELECT count(*)=2 FROM shop.runs")
	items, err := owner.Next(f.ctx, 0, 5)
	mustRun(t, err)
	for _, item := range items {
		p := operator.Payment{TopupID: item.TopupID, PaymentID: externalID(item.TopupID), OwnerID: f.owner, Status: "succeeded", Currency: "USD", AmountCents: "1000"}
		mustRun(t, owner.Record(f.ctx, p.TopupID, RunResult{Payment: &p}))
	}
	mustRun(t, owner.Finish(f.ctx, ""))
	f.checkRun(id, "success", false, "", 5, 5, 0, 0, 5)
	f.money(5000, 5)
}

func TestReconcileStoragePool(t *testing.T) {
	f := reconcileFixture(t)
	f.db.SetMaxOpenConns(1)
	unlocked := func() {
		f.check("SELECT NOT EXISTS(SELECT FROM pg_locks WHERE locktype='advisory' AND classid=435017 AND objid=3)")
	}
	// Откат уже после захвата сеансовой блокировки.
	if _, _, err := f.BeginRun(f.ctx, "invalid"); err == nil {
		t.Fatal("неверный инициатор")
	}
	unlocked()
	ctx, cancel := context.WithCancel(f.ctx)
	id, r, err := f.BeginRun(ctx, "manual")
	mustRun(t, err)
	cancel()
	mustRun(t, r.Finish(f.ctx, ""))
	mustRun(t, r.Close())
	unlocked()
	f.checkRun(id, "success", false, "", 0, 0, 0, 0, 0)
	_, r = startRun(t, f.Shop)
	// Внешнее снятие ключа имитирует неподтверждённое освобождение.
	var released bool
	mustRun(t, r.(*runSession).conn.QueryRowContext(f.ctx, unlockRun).Scan(&released))
	if !released || r.Close() == nil || f.db.Stats().OpenConnections != 0 {
		t.Fatal("не отброшено соединение")
	}
	mustRun(t, f.RecoverRuns(f.ctx))
	unlocked()
}

func TestReconcileStorageDisconnect(t *testing.T) {
	f := reconcileFixture(t)
	p := f.create("lost", 1000, 201)
	p.Status = "succeeded"
	first, r := startRun(t, f.Shop)
	var pid int
	mustRun(t, r.(*runSession).conn.QueryRowContext(f.ctx, "SELECT pg_backend_pid()").Scan(&pid))
	f.check("SELECT pg_terminate_backend($1,2000)", pid)
	if err := r.Record(f.ctx, p.TopupID, RunResult{Payment: &p}); err == nil {
		t.Fatal("запись после потери соединения")
	}
	if err := r.Finish(f.ctx, ""); err == nil {
		t.Fatal("закрытие после потери соединения")
	}
	_ = r.Close()
	f.money(0, 0)
	f.check("SELECT status='running' FROM shop.runs WHERE id=$1", first)
	_, next := startRun(t, f.Shop)
	f.checkRun(first, "error", true, "interrupted", 1, 0, 0, 1, 0)
	if _, err := r.Next(f.ctx, 0, 1); !errors.Is(err, sql.ErrConnDone) {
		t.Fatal(err)
	}
	mustRun(t, next.Record(f.ctx, p.TopupID, RunResult{Payment: &p}))
	mustRun(t, next.Finish(f.ctx, ""))
	f.money(1000, 1)
}

func TestReconcileStoragePause(t *testing.T) {
	f := reconcileFixture(t)
	p := f.create("pause", 1000, 201)
	first, r := startRun(t, f.Shop)
	until, err := r.RetryUntil(f.ctx)
	mustRun(t, err)
	if !until.IsZero() {
		t.Fatal(until)
	}
	want := time.Now().UTC().Truncate(time.Microsecond).Add(2 * time.Hour)
	mustRun(t, r.DeferUntil(f.ctx, want))
	mustRun(t, r.DeferUntil(f.ctx, want.Add(-time.Hour)))
	mustRun(t, r.Record(f.ctx, p.TopupID, RunResult{Problem: "limited"}))
	mustRun(t, r.Close())
	mustRun(t, f.RecoverRuns(f.ctx))
	f.checkRun(first, "error", true, "limited", 1, 0, 1, 0, 0)
	id, r := startRun(t, f.Shop)
	mustRun(t, r.DeferUntil(f.ctx, want.Add(-time.Minute)))
	until, err = r.RetryUntil(f.ctx)
	mustRun(t, err)
	if !until.Equal(want) {
		t.Fatal(until, want)
	}
	mustRun(t, r.Finish(f.ctx, "rate_limited"))
	f.checkRun(id, "error", false, "rate_limited", 1, 0, 0, 1, 0)
}

func TestReconcileStorageCanceledRegistration(t *testing.T) {
	f := reconcileFixture(t)
	stale, r := startRun(t, f.Shop)
	mustRun(t, r.Close())
	// Остановим замену прерванного запуска уже после получения обоих ключей.
	tx, err := f.db.BeginTx(f.ctx, nil)
	mustRun(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(f.ctx, "SELECT id FROM shop.runs WHERE id=$1 FOR UPDATE", stale)
	mustRun(t, err)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, session, err := f.BeginRun(ctx, "timer")
		if session != nil {
			_ = session.Close()
		}
		result <- err
	}()
	f.wait(`SELECT count(*)=2 FROM pg_locks WHERE locktype='advisory'
		AND classid=435017 AND objid IN (2,3) AND granted`)
	cancel()
	if err = <-result; err == nil {
		t.Fatal("регистрация не отменена")
	}
	mustRun(t, tx.Rollback())
	f.wait("SELECT count(*)=0 FROM pg_locks WHERE locktype='advisory' AND classid=435017")
	mustRun(t, f.RecoverRuns(f.ctx))
	f.checkRun(stale, "success", true, "interrupted", 0, 0, 0, 0, 0)
}

func TestReconcileStorageOrder(t *testing.T) {
	f := reconcileFixture(t)
	// Два владельца, одно время создания. Номера должны следовать ID,
	// в следующем запуске приоритет у остатка даже перед более старыми.
	f.exec(`INSERT INTO shop.topups(id,owner_id,key,amount,currency,created_at,status,provider)
		SELECT gen_random_uuid(),owner_id,'test',1000,'USD','2000-01-01','pending','mock'
		FROM shop.wallets LIMIT 2`)
	_, r := startRun(t, f.Shop)
	items, err := r.Next(f.ctx, 0, 2)
	mustRun(t, err)
	if len(items) != 2 || items[0].TopupID >= items[1].TopupID {
		t.Fatal(items)
	}
	mustRun(t, r.Record(f.ctx, items[0].TopupID, RunResult{Problem: "timeout"}))
	mustRun(t, r.Close())
	_, r = startRun(t, f.Shop)
	next, err := r.Next(f.ctx, 0, 2)
	mustRun(t, err)
	if len(next) != 2 || next[0].TopupID != items[1].TopupID || next[1].TopupID != items[0].TopupID {
		t.Fatal(next)
	}
}

func TestReconcileStorageQueueProgress(t *testing.T) {
	f := reconcileFixture(t)
	payments := []operator.Payment{
		f.create("first", 1000, 201),
		f.create("second", 1000, 201),
		f.create("dropped", 1000, 201),
	}
	payments[2].Status = "succeeded"
	// Бюджета хватает на одну позицию. Первые две остаются pending.
	for i, p := range payments {
		_, r := startRun(t, f.Shop)
		items, err := r.Next(f.ctx, 0, 1)
		mustRun(t, err)
		if len(items) != 1 || items[0].TopupID != p.TopupID {
			t.Fatalf("цикл %d: ожидалось %s, получено %v", i+1, p.TopupID, items)
		}
		mustRun(t, r.Record(f.ctx, p.TopupID, RunResult{Payment: &p}))
		mustRun(t, r.Finish(f.ctx, "cycle_timeout"))
		mustRun(t, r.Close())
	}
	f.money(1000, 1)
}
