package shopapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

const foreignOwner = "abababab-abab-4bab-8bab-abababababab"
const foreignTopup = "bcbcbcbc-bcbc-4cbc-8cbc-bcbcbcbcbcbc"
const creditedTopup = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"

func TestShopPostgresRead(t *testing.T) {
	if os.Getenv("SHOP_API_TEST_DB") != "1" {
		t.Skip("отдельный стенд запускает sh scripts/test-shop-api.sh")
	}
	cfg, err := pgx.ParseConfig("sslmode=disable connect_timeout=2")
	if err != nil || cfg.User != "shop_app" || os.Getenv("SHOP_API_FIXTURE_PASSWORD") == "" {
		t.Fatal("используйте отдельную БД с ролью shop_app и паролем для подготовки данных")
	}
	db := stdlib.OpenDB(*cfg)
	defer db.Close()
	adminCfg := cfg.Copy()
	adminCfg.User = "postgres"
	adminCfg.Password = os.Getenv("SHOP_API_FIXTURE_PASSWORD")
	admin := stdlib.OpenDB(*adminCfg)
	defer admin.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	demoAPI := api{
		db: db, now: func() time.Time { return testNow },
		config: Config{OwnerID: testOwner, BuyerToken: testToken},
	}
	mux := http.NewServeMux()
	demoAPI.register(mux)

	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, buyerRequest("GET", path, ""))
		return w
	}
	initial := decodeSnapshot(t, get("/api/me"))
	if initial.BalanceCents != "0" || initial.Currency != "USD" || initial.OwnerID != testOwner ||
		len(initial.Orders) != 2 || initial.Orders[0].PriceCents != "8000" || initial.Orders[0].Status != "unpaid" ||
		initial.Topups == nil || len(initial.Topups) != 0 || initial.Movements == nil || len(initial.Movements) != 0 {
		t.Fatalf("unexpected demo snapshot: %+v", initial)
	}

	// Только тестовые данные. Роль API по-прежнему shop_app.
	executeSQL(t, ctx, admin, `
INSERT INTO shop.wallets(owner_id, balance) VALUES ('`+foreignOwner+`', 8000);
INSERT INTO shop.orders(id, owner_id, price, status) VALUES
 ('aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa', '`+foreignOwner+`', 4321, 'unpaid');
INSERT INTO shop.topups(id, owner_id, key, amount, currency, provider, payment_id, created_at, status) VALUES
 ('`+testTopup+`', '`+testOwner+`', 'pending', 1230, 'USD', 'mock', NULL, '2026-12-22 11:58:30+00', 'pending'),
 ('`+foreignTopup+`', '`+foreignOwner+`', 'foreign', 8000, 'USD', 'mock', 'foreign-payment', '2026-12-22 11:57:00+00', 'credited');
INSERT INTO shop.issues(id, topup_id, provider, reason, created_at, resolved_at) VALUES
 (gen_random_uuid(), '`+testTopup+`', 'mock', 'old_issue', '2026-12-22 11:58:50+00', NULL),
 (gen_random_uuid(), '`+testTopup+`', 'mock', 'payment_mismatch', '2026-12-22 11:59:00+00', NULL),
 (gen_random_uuid(), '`+testTopup+`', 'mock', 'resolved_issue', '2026-12-22 11:59:01+00', '2026-12-22 11:59:02+00');
INSERT INTO shop.inbox(id, provider, event_id, received_at, signed_at, facts, body_sha256, next_try_at)
 VALUES ('eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee', 'mock', 'foreign-event', now(), now(), '{}', decode(repeat('00', 32), 'hex'), now());
INSERT INTO shop.ledger(id, owner_id, delta, posted_at, source, topup_id, provider, payment_id, inbox_id) VALUES
 (gen_random_uuid(), '`+foreignOwner+`', 8000, '2026-12-22 11:57:01+00', 'webhook', '`+foreignTopup+`', 'mock', 'foreign-payment',
  'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee');
`)

	pending := decodeTopup(t, get("/api/topups/"+testTopup), 200)
	if pending.ID != testTopup || pending.Currency != "USD" || pending.Status != "pending" ||
		pending.PaymentID != nil || pending.Source != nil || pending.RunID != nil || pending.CreditedAt != nil ||
		pending.AgeSeconds == nil || *pending.AgeSeconds != 90 || !pending.LongPending ||
		!pending.NeedsReview || pending.ReviewReason == nil || *pending.ReviewReason != "payment_mismatch" {
		t.Fatalf("unexpected pending topup: %+v", pending)
	}
	for _, id := range []string{foreignTopup, "ffffffff-ffff-4fff-8fff-ffffffffffff"} {
		expectError(t, get("/api/topups/"+id), 404, "not_found")
	}
	before := decodeSnapshot(t, get("/api/me"))
	if len(before.Orders) != 2 || len(before.Topups) != 1 || before.Topups[0].ID != testTopup ||
		len(before.Movements) != 0 || before.BalanceCents != "0" {
		t.Fatalf("snapshot included data outside the owner: %+v", before)
	}

	t.Run("create reads its committed local projection", func(t *testing.T) {
		for _, tc := range []struct {
			id     string
			status int
		}{{testTopup, 201}, {testTopup, 200}, {testTopup, 202}, {foreignTopup, 202}} {
			mux := http.NewServeMux()
			cmd := testCommands{create: func(_ context.Context, owner, key string, cents int64, currency string) (string, int, error) {
				if owner != testOwner || key != testKey || cents != 1230 || currency != "USD" {
					t.Fatal("wrong create command")
				}
				return tc.id, tc.status, nil
			}}
			Register(mux, db, cmd, Config{OwnerID: testOwner, BuyerToken: testToken})
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, buyerRequest("POST", "/api/topups", `{"amount":"12,3","currency":"USD"}`))
			if tc.id == foreignTopup {
				expectError(t, w, 503, "temporarily_unavailable")
				if w.Header().Get("Location") != "" {
					t.Fatal("foreign ID leaked via Location")
				}
				continue
			}
			created := decodeTopup(t, w, tc.status)
			if created.ID != tc.id || created.AmountCents != "1230" || w.Header().Get("Location") != "/api/topups/"+tc.id {
				t.Fatalf("unexpected create result: %+v", created)
			}
		}
	})

	tx, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	executeSQL(t, ctx, tx, "LOCK TABLE shop.orders IN ACCESS EXCLUSIVE MODE")
	reply := make(chan *httptest.ResponseRecorder, 1)
	go func() { reply <- get("/api/me") }()
	// GET /api/me успевает прочитать баланс и блокируется на следующем запросе.
	waitForBlockedReader(t, ctx, admin)
	executeSQL(t, ctx, tx, `
UPDATE shop.wallets SET balance = 10100 WHERE owner_id = '`+testOwner+`';
INSERT INTO shop.topups(id, owner_id, key, amount, currency, provider, payment_id, created_at, status) VALUES
 ('`+creditedTopup+`', '`+testOwner+`', 'credited', 10100, 'USD', 'mock', 'shop-payment', '2026-12-22 11:59:00+00', 'credited');
INSERT INTO shop.runs(id, trigger_kind, started_at, finished_at, status)
 VALUES ('bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb', 'manual', '2026-12-22 11:59:05+00', '2026-12-22 11:59:10+00', 'success');
INSERT INTO shop.run_items(run_id, topup_id, position, result, checked_at)
 VALUES ('bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb', '`+creditedTopup+`', 1, 'checked', '2026-12-22 11:59:09+00');
INSERT INTO shop.ledger(id, owner_id, delta, posted_at, source, topup_id, provider, payment_id, run_id)
 VALUES (gen_random_uuid(), '`+testOwner+`', 10100, '2026-12-22 14:59:09+03', 'reconciliation',
 '`+creditedTopup+`', 'mock', 'shop-payment', 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb');
`)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case w := <-reply:
		old := decodeSnapshot(t, w)
		if old.BalanceCents != "0" || len(old.Movements) != 0 || len(old.Topups) != 1 {
			t.Fatalf("inconsistent old snapshot: %+v", old)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	after := decodeSnapshot(t, get("/api/me"))
	if after.BalanceCents != "10100" || len(after.Orders) != 2 || len(after.Topups) != 2 || len(after.Movements) != 1 {
		t.Fatalf("inconsistent new snapshot: %+v", after)
	}
	credited := decodeTopup(t, get("/api/topups/"+creditedTopup), 200)
	m := after.Movements[0]
	if credited.Status != "credited" || credited.AgeSeconds != nil || credited.LongPending ||
		credited.NeedsReview || credited.ReviewReason != nil || credited.Source == nil || *credited.Source != "reconciliation" ||
		credited.CreditedAt == nil || credited.CreditedAt.Format(time.RFC3339) != "2026-12-22T11:59:09Z" ||
		credited.PaymentID == nil || *credited.PaymentID != "shop-payment" || credited.RunID == nil ||
		m.Source != "reconciliation" || m.AmountCents != "10100" || m.Currency != "USD" ||
		m.OrderID != nil || m.RunID == nil || *m.RunID != *credited.RunID ||
		m.TopupID == nil || *m.TopupID != creditedTopup || m.PaymentID == nil || *m.PaymentID != *credited.PaymentID ||
		!m.OccurredAt.Equal(*credited.CreditedAt) || after.Topups[0].ID != creditedTopup {
		t.Fatalf("unexpected credited topup or movement: %+v %+v", credited, m)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	expectError(t, get("/api/me"), 503, "temporarily_unavailable")
	expectError(t, get("/api/topups/"+testTopup), 503, "temporarily_unavailable")
}

func waitForBlockedReader(t *testing.T, ctx context.Context, admin *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var blocked bool
		err := admin.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM pg_stat_activity
  WHERE usename = 'shop_app' AND wait_event_type = 'Lock' AND query LIKE '%FROM shop.orders%'
)`).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("GET /api/me did not reach the orders read")
		case <-tick.C:
		}
	}
}

func executeSQL(t *testing.T, ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, fixture string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, fixture); err != nil {
		t.Fatal(err)
	}
}

func decodeSnapshot(t *testing.T, w *httptest.ResponseRecorder) snapshot {
	t.Helper()
	var v snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != 200 {
		t.Fatalf("unexpected snapshot: HTTP %d: %s (%v)", w.Code, w.Body, err)
	}
	return v
}

func decodeTopup(t *testing.T, w *httptest.ResponseRecorder, status int) topupView {
	t.Helper()
	var v topupView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != status {
		t.Fatalf("unexpected topup: HTTP %d: %s (%v)", w.Code, w.Body, err)
	}
	return v
}
