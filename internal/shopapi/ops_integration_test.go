package shopapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestOpsPostgresAC18(t *testing.T) {
	if os.Getenv("SHOP_OPS_TEST_DB") != "1" {
		t.Skip("отдельный стенд запускает sh scripts/test-reconcile-ops.sh")
	}
	cfg, err := pgx.ParseConfig("sslmode=disable connect_timeout=2")
	if err != nil || cfg.User != "shop_app" || os.Getenv("SHOP_OPS_FIXTURE_PASSWORD") == "" {
		t.Fatal("используйте отдельную БД с ролью shop_app и паролем для подготовки данных")
	}
	db := stdlib.OpenDB(*cfg)
	defer db.Close()
	adminCfg := cfg.Copy()
	adminCfg.User = "postgres"
	adminCfg.Password = os.Getenv("SHOP_OPS_FIXTURE_PASSWORD")
	admin := stdlib.OpenDB(*adminCfg)
	defer admin.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	mux := http.NewServeMux()
	Register(mux, db, nil, Config{OwnerID: testOwner, BuyerToken: testToken})
	RegisterOps(mux, db, nil, opsTestToken)
	get := func(path string) *json.Decoder {
		t.Helper()
		w := opsRequest(mux, "GET", path, "", opsTestToken)
		if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected report: HTTP %d %v %s", w.Code, w.Header(), w.Body)
		}
		return json.NewDecoder(w.Body)
	}
	history := func() []opsRun {
		t.Helper()
		var result struct{ Runs []opsRun }
		decoder := get(opsPath)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&result); err != nil || result.Runs == nil {
			t.Fatalf("invalid history: %v", err)
		}
		return result.Runs
	}
	detail := func(id string) opsRun {
		t.Helper()
		var result opsRun
		decoder := get(opsPath + "/" + id)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if len(history()) != 0 {
		t.Fatal("expected empty history in the new database")
	}
	expectError(t, opsRequest(mux, "GET", opsPath+"/"+opsTestRun, "", opsTestToken), 404, "not_found")

	// Three independent AC18 plans with five $10 topups each.
	// Use a second owner for all but the first topup in each plan.
	executeSQL(t, ctx, admin, `
INSERT INTO shop.wallets(owner_id, balance) VALUES ('`+foreignOwner+`', 6000);
UPDATE shop.wallets SET balance = 3000 WHERE owner_id = '`+testOwner+`';
INSERT INTO shop.runs(id, trigger_kind, started_at, finished_at, status, interrupted, reason)
SELECT ('faaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa' || n)::uuid, trigger,
       '2026-12-22 12:00:00+03'::timestamptz + n * interval '1 minute',
       '2026-12-22 12:00:10+03'::timestamptz + n * interval '1 minute',
       status, interrupted, reason
FROM (VALUES (1, 'manual', 'partial', false, 'lookup_failed'),
             (2, 'timer', 'partial', true, 'interrupted'),
             (3, 'startup', 'success', true, 'interrupted')) AS plans(n, trigger, status, interrupted, reason);
INSERT INTO shop.topups(id, owner_id, key, amount, currency, provider, payment_id, created_at, status)
SELECT ('abbaabba-abba-4aba-8aba-abbaabbaab' || n || pos)::uuid,
       CASE WHEN pos = 1 THEN '`+testOwner+`'::uuid ELSE '`+foreignOwner+`'::uuid END,
       'key-' || n || '-' || pos, 1000, 'USD', 'mock', 'payment-' || n || '-' || pos, '2026-12-22 12:00:00+03'::timestamptz,
       CASE WHEN n = 3 OR pos <= 2 THEN 'credited' ELSE 'pending' END
FROM generate_series(1, 3) AS n CROSS JOIN generate_series(1, 5) AS pos;
INSERT INTO shop.run_items(run_id, topup_id, position, result, reason, checked_at)
SELECT ('faaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa' || n)::uuid,
       ('abbaabba-abba-4aba-8aba-abbaabbaab' || n || pos)::uuid, pos,
       CASE WHEN n = 3 OR pos <= 2 THEN 'checked' WHEN n = 1 AND pos <= 4 THEN 'problem' ELSE 'todo' END,
       CASE WHEN n = 1 AND pos BETWEEN 3 AND 4 THEN 'lookup_failed' END,
       CASE WHEN n = 3 OR pos <= 2 THEN '2026-12-22 12:00:05+03'::timestamptz END
FROM generate_series(1, 3) AS n CROSS JOIN generate_series(1, 5) AS pos;
INSERT INTO shop.ledger(id, owner_id, delta, posted_at, source, topup_id, provider, payment_id, run_id)
SELECT gen_random_uuid(), t.owner_id, 1000, '2026-12-22 12:00:05+03'::timestamptz + i.position * interval '1 second',
       'reconciliation', t.id, 'mock', t.payment_id, i.run_id
FROM shop.run_items i JOIN shop.topups t ON t.id = i.topup_id WHERE i.result = 'checked';
`)
	baseline := history()
	if len(baseline) != 3 {
		t.Fatalf("got %d runs", len(baseline))
	}
	for i, want := range []struct {
		checked, problematic, unprocessed int64
		recovered                         int
		interrupted                       bool
		status, trigger, reason           string
	}{
		{5, 0, 0, 5, true, "success", "startup", "interrupted"},
		{2, 0, 3, 2, true, "partial", "timer", "interrupted"},
		{2, 2, 1, 2, false, "partial", "manual", "lookup_failed"},
	} {
		run := baseline[i]
		n := 3 - i
		id := fmt.Sprintf("faaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa%d", n)
		if run.RunID != id || run.Planned != 5 || run.Checked != want.checked ||
			run.Problematic != want.problematic || run.Unprocessed != want.unprocessed ||
			run.Recovered != want.recovered || run.Interrupted != want.interrupted || run.Status != want.status ||
			run.Trigger != want.trigger || run.Reason == nil || *run.Reason != want.reason || run.FinishedAt == nil ||
			run.StartedAt.Format(time.RFC3339) != fmt.Sprintf("2026-12-22T09:0%d:00Z", n) ||
			run.FinishedAt.Format(time.RFC3339) != fmt.Sprintf("2026-12-22T09:0%d:10Z", n) ||
			len(run.Recoveries) != want.recovered {
			t.Fatalf("unexpected AC18 result: %+v", run)
		}
		for j, r := range run.Recoveries {
			if r.AmountCents != "1000" || r.Currency != "USD" || !uuidV4.MatchString(r.MovementID) ||
				r.TopupID != fmt.Sprintf("abbaabba-abba-4aba-8aba-abbaabbaab%d%d", n, j+1) ||
				r.PaymentID != fmt.Sprintf("payment-%d-%d", n, j+1) ||
				r.CreditedAt.Format(time.RFC3339) != fmt.Sprintf("2026-12-22T09:00:%02dZ", 6+j) {
				t.Fatalf("unexpected recovery: %+v", r)
			}
		}
		if !reflect.DeepEqual(run, detail(id)) {
			t.Fatal("detail and history disagree")
		}
	}
	me := func() snapshot { return decodeSnapshot(t, opsRequest(mux, "GET", "/api/me", "", testToken)) }
	buyer := me()
	if buyer.BalanceCents != "3000" || len(buyer.Movements) != 3 || len(buyer.Topups) != 3 {
		t.Fatal("buyer projection contains foreign movements or misses own recoveries")
	}
	expectError(t, opsRequest(mux, "GET", opsPath+"/"+baseline[0].RunID, "", testToken), 401, "unauthorized")
	expectError(t, opsRequest(mux, "GET", "/api/topups/"+baseline[0].Recoveries[1].TopupID, "", testToken), 404, "not_found")

	// A later plan may contain an old todo without altering earlier reports.
	executeSQL(t, ctx, admin, `
INSERT INTO shop.runs(id, trigger_kind, started_at, status)
VALUES ('`+opsTestRun+`', 'manual', '2026-12-22 12:04:00+03', 'running');
INSERT INTO shop.run_items(run_id, topup_id, position, result)
VALUES ('`+opsTestRun+`', 'abbaabba-abba-4aba-8aba-abbaabbaab15', 1, 'todo');
`)
	after := history()
	if len(after) != 4 || !reflect.DeepEqual(after[1:], baseline) || !reflect.DeepEqual(buyer, me()) {
		t.Fatal("subsequent plan changed earlier reports or the buyer projection")
	}
	running := after[0]
	if running.RunID != opsTestRun || running.Status != "running" || running.Interrupted ||
		running.Planned != 1 || running.Unprocessed != 1 || running.Checked != 0 || running.Problematic != 0 ||
		running.Recovered != 0 || running.Recoveries == nil || running.FinishedAt != nil || running.Reason != nil {
		t.Fatalf("unexpected running report: %+v", running)
	}
	// Freeze the recovery query after the report has read the plan.
	tx, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	executeSQL(t, ctx, tx, "LOCK TABLE shop.ledger IN ACCESS EXCLUSIVE MODE")
	reply := make(chan *httptest.ResponseRecorder, 1)
	go func() { reply <- opsRequest(mux, "GET", opsPath+"/"+opsTestRun, "", opsTestToken) }()
	waitForBlockedOpsLedger(t, ctx, admin)
	executeSQL(t, ctx, tx, `
UPDATE shop.run_items
SET result = 'checked', checked_at = '2026-12-22 12:04:01+03'
WHERE run_id = '`+opsTestRun+`';
UPDATE shop.topups SET status = 'credited' WHERE id = 'abbaabba-abba-4aba-8aba-abbaabbaab15';
UPDATE shop.wallets SET balance = balance + 1000 WHERE owner_id = '`+foreignOwner+`';
INSERT INTO shop.ledger(id, owner_id, delta, posted_at, source, topup_id, provider, payment_id, run_id)
VALUES (gen_random_uuid(), '`+foreignOwner+`', 1000, '2026-12-22 12:04:01+03', 'reconciliation',
 'abbaabba-abba-4aba-8aba-abbaabbaab15', 'mock', 'payment-1-5', '`+opsTestRun+`');
`)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case w := <-reply:
		var old opsRun
		if err := json.Unmarshal(w.Body.Bytes(), &old); err != nil || w.Code != 200 || !reflect.DeepEqual(old, running) {
			t.Fatalf("report mixed committed snapshots: HTTP %d %s", w.Code, w.Body)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if current := detail(opsTestRun); current.Checked != 1 || current.Recovered != 1 || current.Unprocessed != 0 ||
		len(current.Recoveries) != 1 || current.Recoveries[0].PaymentID != "payment-1-5" {
		t.Fatalf("new report missed committed batch: %+v", current)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	expectError(t, opsRequest(mux, "GET", opsPath, "", opsTestToken), 503, "temporarily_unavailable")
}

func waitForBlockedOpsLedger(t *testing.T, ctx context.Context, admin *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var blocked bool
		err := admin.QueryRowContext(ctx, `
SELECT EXISTS (
    SELECT 1 FROM pg_stat_activity
    WHERE usename = 'shop_app' AND wait_event_type = 'Lock' AND query LIKE '%FROM shop.ledger%'
)`).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("the ops reader did not reach the recovery query")
		case <-tick.C:
		}
	}
}
