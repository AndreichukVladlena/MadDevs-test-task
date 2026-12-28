package shop

import (
	"context"
	"errors"
	"testing"

	"maddevs.test/payments/internal/operator"
)

func TestReconcileStorageWebhook(t *testing.T) {
	f := reconcileFixture(t)
	a := f.create("webhook", 1000, 201)
	b := f.create("reconciliation", 1000, 201)
	c := f.create("race", 1000, 201)
	a.Status, b.Status, c.Status = "succeeded", "succeeded", "succeeded"
	id, r := startRun(t, f.Shop)
	late := f.create("late", 1000, 201)
	f.deliver(a, "succeeded", "credited")
	mustRun(t, r.Record(f.ctx, a.TopupID, RunResult{Payment: &a}))
	mustRun(t, r.Record(f.ctx, b.TopupID, RunResult{Payment: &b}))
	f.deliver(b, "succeeded", "duplicate")
	f.check("SELECT source='webhook' AND run_id IS NULL FROM shop.ledger WHERE topup_id=$1", a.TopupID)
	f.check("SELECT source='reconciliation' AND run_id=$2 FROM shop.ledger WHERE topup_id=$1", b.TopupID, id)
	// Оба обработчика уже держат свои строки работы, прежде чем
	// откроем им доступ к одному кошельку.
	e := f.event(c, "succeeded")
	f.accept(e, false)
	tx, err := f.db.BeginTx(f.ctx, nil)
	mustRun(t, err)
	defer tx.Rollback()
	_, err = lockWallet(f.ctx, tx, f.owner)
	mustRun(t, err)
	results := make(chan error, 2)
	go func() { results <- r.Record(f.ctx, c.TopupID, RunResult{Payment: &c}) }()
	go func() { _, err := f.process(f.ctx); results <- err }()
	f.wait(`SELECT count(*)=2 FROM pg_stat_activity WHERE usename=current_user
			AND query LIKE 'SELECT balance FROM shop.wallets%' AND wait_event_type='Lock'`)
	mustRun(t, tx.Rollback())
	mustRun(t, <-results)
	mustRun(t, <-results)
	f.check(`SELECT (l.source='webhook' AND l.inbox_id=i.id AND i.result='credited')
			OR (l.source='reconciliation' AND l.run_id=$3 AND i.result='duplicate')
			FROM shop.inbox i CROSS JOIN shop.ledger l WHERE i.event_id=$1 AND l.topup_id=$2`, e.EventID, c.TopupID, id)
	f.money(3000, 3)
	f.deliver(c, "succeeded", "duplicate")
	f.money(3000, 3)
	if err = r.Record(f.ctx, late.TopupID, RunResult{Payment: &late}); err == nil {
		t.Fatal("позиция вне плана")
	}
	items, err := r.Next(f.ctx, 1, 25)
	mustRun(t, err)
	if len(items) != 2 || items[0].TopupID != b.TopupID || items[1].TopupID != c.TopupID {
		t.Fatal(items)
	}
	mustRun(t, r.Finish(f.ctx, ""))
	f.check("SELECT status='success' FROM shop.runs WHERE id=$1", id)
	if err = r.Unexpected(f.ctx, late.TopupID, late.PaymentID); err == nil {
		t.Fatal("запись после завершения")
	}
}

func TestReconcileStorageRollback(t *testing.T) {
	f := reconcileFixture(t)
	p := f.create("rollback", 1000, 201)
	p.Status = "succeeded"
	fault := &failingConnector{}
	s := f.fail(fault)
	s.db.SetMaxOpenConns(1)
	id, r := startRun(t, s)
	fault.failSQL = "UPDATE shop.run_items"
	if err := r.Record(f.ctx, p.TopupID, RunResult{Payment: &p}); err == nil || fault.hits.Load() != 1 {
		t.Fatal(err)
	}
	f.money(0, 0)
	f.check("SELECT status='pending' FROM shop.topups WHERE id=$1", p.TopupID)
	f.check("SELECT result='todo' FROM shop.run_items WHERE run_id=$1", id)
	fault.failSQL = ""
	fault.loseCommit = true
	mustRun(t, r.Record(f.ctx, p.TopupID, RunResult{Payment: &p}))
	if fault.hits.Load() != 2 {
		t.Fatal("не воспроизведена потеря ответа COMMIT")
	}
	f.money(1000, 1)
	fault.loseCommit = false
	mustRun(t, r.Record(f.ctx, p.TopupID, RunResult{Problem: "ambiguous_lookup"}))
	f.check("SELECT count(*)=0 FROM shop.issues")
	fault.loseCommit = true
	mustRun(t, r.Finish(f.ctx, ""))
	if fault.hits.Load() != 3 {
		t.Fatal("не воспроизведена потеря ответа при закрытии")
	}
	f.checkRun(id, "success", false, "", 1, 1, 0, 0, 1)
}

func TestReconcileStorageFailedRegistration(t *testing.T) {
	f := reconcileFixture(t)
	f.create("pending", 1000, 201)
	fault := &failingConnector{failSQL: "INSERT INTO shop.run_items"}
	s := f.fail(fault)
	s.db.SetMaxOpenConns(1)
	fail := func() {
		t.Helper()
		if id, r, err := s.BeginRun(f.ctx, "manual"); err == nil || r != nil || id != "" {
			t.Fatal(id, r, err)
		}
		f.check("SELECT NOT EXISTS(SELECT FROM pg_locks WHERE locktype='advisory' AND classid=435017 AND objid=3)")
	}
	fail()
	f.check("SELECT count(*)=0 FROM shop.runs")
	fault.failSQL = ""
	fault.loseCommit = true
	fail()
	f.check("SELECT count(*)=1 FROM shop.runs WHERE status='running'")
	mustRun(t, f.RecoverRuns(f.ctx))
	f.check("SELECT count(*)=1 FROM shop.runs WHERE interrupted AND status='error'")
}

func TestReconcileStorageAbsent(t *testing.T) {
	f := reconcileFixture(t)
	known := f.create("known", 1000, 201)
	f.mock.create = func(context.Context, operator.CreateRequest) (operator.Payment, error) {
		return operator.Payment{}, errors.New("timeout")
	}
	unknown := f.create("unknown", 2000, 202)
	blocked := f.create("blocked", 3000, 202)
	timeout := f.create("timeout", 4000, 202)
	repeated := f.create("repeat", 5000, 202)
	id, r := startRun(t, f.Shop)
	bad := blocked
	bad.Currency = "EUR"
	f.deliver(bad, "succeeded", "conflict")
	for _, p := range []operator.Payment{known, blocked} {
		req, err := r.PrepareResume(f.ctx, p.TopupID)
		if err != nil || req != nil {
			t.Fatal(req, err)
		}
	}
	f.check("SELECT reason='payment_absent' AND payment_id=$2 FROM shop.issues WHERE topup_id=$1", known.TopupID, known.PaymentID)
	for _, p := range []operator.Payment{unknown, timeout, repeated} {
		req, err := r.PrepareResume(f.ctx, p.TopupID)
		if err != nil || req == nil || req.TopupID != p.TopupID || req.OwnerID != f.owner || req.AmountCents != p.AmountCents || req.Currency != "USD" {
			t.Fatal(req, err)
		}
	}
	req, err := r.PrepareResume(f.ctx, repeated.TopupID)
	if err != nil || req != nil {
		t.Fatal(req, err)
	}
	unknown.Status = "succeeded"
	mustRun(t, r.Record(f.ctx, unknown.TopupID, RunResult{Payment: &unknown}))
	mustRun(t, r.Record(f.ctx, timeout.TopupID, RunResult{Problem: "timeout"}))
	mustRun(t, r.Finish(f.ctx, ""))
	f.checkRun(id, "partial", false, "payment_absent", 5, 1, 4, 0, 1)
	f.check("SELECT status='pending' AND payment_id IS NULL FROM shop.topups WHERE id=$1", timeout.TopupID)
	f.check("SELECT count(*)=2 FROM shop.issues")
	f.money(2000, 1)
}

func TestReconcileStorageIssues(t *testing.T) {
	f := reconcileFixture(t)
	a := f.create("ambiguous", 1000, 201)
	b := f.create("mismatch", 1000, 201)
	c := f.create("amount", 1000, 201)
	d := f.create("final", 1000, 201)
	e := f.create("reference", 1000, 201)
	id, r := startRun(t, f.Shop)
	mustRun(t, r.Record(f.ctx, a.TopupID, RunResult{Problem: "ambiguous_lookup"}))
	mustRun(t, r.Record(f.ctx, b.TopupID, RunResult{Problem: "payment_mismatch"}))
	bad := c
	bad.Status = "succeeded"
	bad.AmountCents = "1001"
	mustRun(t, r.Record(f.ctx, c.TopupID, RunResult{Payment: &bad}))
	f.deliver(d, "failed", "rejected")
	d.Status = "succeeded"
	mustRun(t, r.Record(f.ctx, d.TopupID, RunResult{Payment: &d}))
	mustRun(t, r.Record(f.ctx, e.TopupID, RunResult{Payment: &d}))
	mustRun(t, r.Unexpected(f.ctx, externalID(a.TopupID), "unrequested"))
	mustRun(t, r.Unexpected(f.ctx, "invalid", "malformed"))
	mustRun(t, r.Finish(f.ctx, ""))
	mustRun(t, r.Close())
	f.checkRun(id, "error", false, "ambiguous_lookup", 5, 0, 5, 0, 0)
	f.check("SELECT count(*)=5 FROM shop.issues i JOIN shop.run_items t USING(topup_id) WHERE t.run_id=$1 AND i.reason=t.reason AND resolved_at IS NULL", id)
	f.check("SELECT topup_id IS NULL AND claimed_ref=$1 FROM shop.issues WHERE payment_id='unrequested'", externalID(a.TopupID))
	f.check("SELECT topup_id IS NULL AND claimed_ref IS NULL AND next_try_at IS NULL FROM shop.issues WHERE payment_id='malformed'")
	f.deliver(c, "succeeded", "conflict")
	f.money(0, 0)
	id, r = startRun(t, f.Shop)
	a.Status, b.Status, c.Status = "authorized", "failed", "succeeded"
	for _, p := range []operator.Payment{a, b, c, e} {
		mustRun(t, r.Record(f.ctx, p.TopupID, RunResult{Payment: &p}))
	}
	mustRun(t, r.Finish(f.ctx, ""))
	f.checkRun(id, "success", false, "", 4, 4, 0, 0, 1)
	f.check("SELECT count(*)=4 FROM shop.issues WHERE resolved_at IS NOT NULL AND next_try_at IS NULL")
	f.check("SELECT count(*)=3 FROM shop.issues WHERE resolved_at IS NULL AND (topup_id IS NULL OR reason='final_state_conflict')")
	f.check("SELECT status='rejected' FROM shop.topups WHERE id=$1", b.TopupID)
	f.check("SELECT status='pending' FROM shop.topups WHERE id=$1", a.TopupID)
	f.money(1000, 1)
}

func TestReconcileStorageStaleAbsent(t *testing.T) {
	f := reconcileFixture(t)
	f.mock.create = func(context.Context, operator.CreateRequest) (operator.Payment, error) {
		return operator.Payment{}, context.DeadlineExceeded
	}
	p := f.create("race", 10000, 202)
	_, r := startRun(t, f.Shop)
	items, err := r.Next(f.ctx, 0, 1)
	mustRun(t, err)
	if len(items) != 1 || items[0].TopupID != p.TopupID {
		t.Fatal(items)
	}
	// Оператор ещё не видел платёж при lookup. До обработки absent
	// параллельный повтор уже получил и привязал внешний идентификатор.
	f.mock.create = nil
	f.create("race", 10000, 200)
	req, err := r.PrepareResume(f.ctx, p.TopupID)
	if req != nil {
		t.Fatal("повторное создание уже связанного платежа")
	}
	f.check("SELECT count(*)=0 FROM shop.issues")
	f.deliver(p, "succeeded", "credited")
	f.money(10000, 1)
	if !errors.Is(err, ErrStaleAbsent) {
		t.Fatalf("нужно перечитать статус оператора, получено %v", err)
	}
}
