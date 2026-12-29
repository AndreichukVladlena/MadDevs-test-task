package shopapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"maddevs.test/payments/internal/shop"
)

const (
	paymentOrder       = "22222222-2222-4222-8222-222222222221"
	secondPaymentOrder = "22222222-2222-4222-8222-222222222222"
	foreignOrder       = "abababab-abab-4bab-8bab-abababababac"
	missingOrder       = "abababab-abab-4bab-8bab-abababababad"
	paymentAttempt     = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"
	refusedAttempt     = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2"
	paymentMovement    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3"
	paymentKey         = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa4"
)

type testOrderPayments func(context.Context, string, string, string) (shop.PaymentResult, error)

func (f testOrderPayments) PayOrder(ctx context.Context, owner, order, key string) (shop.PaymentResult, error) {
	return f(ctx, owner, order, key)
}

func servePaymentTest(mux *http.ServeMux, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestOrderPaymentRouting(t *testing.T) {
	mux := http.NewServeMux()
	cfg := Config{OwnerID: testOwner, BuyerToken: testToken}
	Register(mux, nil, testCommands{}, cfg)
	RegisterOrderPayments(mux, nil, nil, cfg)
	path := "/api/orders/" + paymentOrder + "/pay"

	for _, method := range []string{"GET", "HEAD", "OPTIONS"} {
		w := servePaymentTest(mux, buyerRequest(method, path, "{}"))
		expectError(t, w, 405, "method_not_allowed")
		if w.Header().Get("Allow") != "POST" {
			t.Fatalf("%s Allow = %q", method, w.Header().Get("Allow"))
		}
	}
	for _, target := range []string{
		"/api/orders/" + paymentOrder, path + "/extra", "/api/orders/bad-id/pay",
	} {
		expectError(t, servePaymentTest(mux, buyerRequest("POST", target, "{}")), 404, "not_found")
	}
	for _, tokens := range [][]string{nil, {"other-token"}, {testToken, testToken}} {
		req := buyerRequest("POST", path, "{}")
		req.Header["X-Demo-Token"] = tokens
		expectError(t, servePaymentTest(mux, req), 401, "unauthorized")
	}
	expectError(t, servePaymentTest(mux, buyerRequest("POST", path+"?owner_id=other", "{}")), 400, "invalid_request")
}

func TestOrderPaymentPostgresHTTP(t *testing.T) {
	if os.Getenv("SHOP_PAYMENT_API_TEST_DB") != "1" {
		t.Skip("отдельный стенд запускает sh scripts/test-payment-api.sh")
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

	executeSQL(t, ctx, admin, `
INSERT INTO shop.wallets(owner_id, balance) VALUES ('`+foreignOwner+`', 8000);
INSERT INTO shop.orders(id, owner_id, price, status) VALUES ('`+foreignOrder+`', '`+foreignOwner+`', 4321, 'unpaid');`)

	var command testOrderPayments
	calls := 0
	newMux := func() *http.ServeMux {
		mux := http.NewServeMux()
		cfg := Config{OwnerID: testOwner, BuyerToken: testToken}
		Register(mux, db, testCommands{}, cfg)
		RegisterOrderPayments(mux, db, testOrderPayments(func(ctx context.Context, owner, order, key string) (shop.PaymentResult, error) {
			calls++
			if command == nil {
				t.Fatal("invalid request reached PayOrder")
			}
			return command(ctx, owner, order, key)
		}), cfg)
		return mux
	}
	mux := newMux()
	post := func(id, key, body string) *http.Request {
		req := buyerRequest("POST", "/api/orders/"+id+"/pay", body)
		req.Header.Set("Idempotency-Key", key)
		return req
	}
	getMe := func() snapshot {
		return decodeSnapshot(t, servePaymentTest(mux, buyerRequest("GET", "/api/me", "")))
	}

	for _, id := range []string{foreignOrder, missingOrder} {
		for _, key := range []string{testKey, ""} {
			req := post(id, key, `{"price_cents":"1"}`)
			expectError(t, servePaymentTest(mux, req), 404, "not_found")
			req = post(id, key, "broken")
			req.Header.Del("Content-Type")
			expectError(t, servePaymentTest(mux, req), 404, "not_found")
		}
	}
	for _, body := range []string{
		"", "null", "[]", "{", "{}{}", "{}" + strings.Repeat(" ", maxBodyBytes),
		`{"price_cents":"1"}`, `{"owner_id":"` + foreignOwner + `"}`,
	} {
		expectError(t, servePaymentTest(mux, post(paymentOrder, testKey, body)), 400, "invalid_request")
	}
	for _, key := range []string{"", strings.ToUpper(testKey), strings.Replace(testKey, "-4bbb-", "-1bbb-", 1), testKey + "," + testKey} {
		expectError(t, servePaymentTest(mux, post(paymentOrder, key, "{}")), 400, "invalid_key")
	}
	req := post(paymentOrder, testKey, "{}")
	req.Header.Add("Idempotency-Key", testKey)
	expectError(t, servePaymentTest(mux, req), 400, "invalid_key")
	req = post(paymentOrder, testKey, "{}")
	req.Header.Set("Content-Type", "text/plain")
	expectError(t, servePaymentTest(mux, req), 415, "unsupported_media_type")

	before := getMe()
	if before.BalanceCents != "0" || len(before.Orders) != 2 || before.Orders[0].Status != "unpaid" ||
		before.Orders[1].Status != "unpaid" || len(before.Movements) != 0 {
		t.Fatalf("unexpected snapshot after rejected requests: %+v", before)
	}
	var foreignBalance int64
	var foreignStatus string
	err = db.QueryRowContext(ctx, `
SELECT w.balance, o.status FROM shop.orders o JOIN shop.wallets w USING (owner_id)
WHERE o.id = $1`, foreignOrder).Scan(&foreignBalance, &foreignStatus)
	if err != nil || foreignBalance != 8000 || foreignStatus != "unpaid" {
		t.Fatalf("foreign order or balance changed: %d %q (%v)", foreignBalance, foreignStatus, err)
	}

	savedRefusal := shop.PaymentResult{AttemptID: refusedAttempt, OrderID: paymentOrder, Outcome: "insufficient"}
	savedPayment := shop.PaymentResult{
		AttemptID: paymentAttempt, OrderID: paymentOrder, Outcome: "paid", AmountCents: 8000, MovementID: paymentMovement,
	}
	debitCommitted := false
	command = func(ctx context.Context, owner, order, key string) (shop.PaymentResult, error) {
		if owner != testOwner {
			t.Fatalf("unexpected owner: %q", owner)
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("payment command missing deadline")
		}
		switch {
		case order == secondPaymentOrder && key == testKey:
			return shop.PaymentResult{}, fmt.Errorf("payment: %w", shop.ErrKeyConflict)
		case order == paymentOrder && key == testKey:
			return savedRefusal, nil
		case order == paymentOrder && key == paymentKey:
			if !debitCommitted {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				executeSQL(t, ctx, tx, `
UPDATE shop.wallets SET balance = 2000 WHERE owner_id = '`+testOwner+`';
UPDATE shop.orders SET status = 'paid' WHERE id = '`+paymentOrder+`';
INSERT INTO shop.attempts(id, owner_id, order_id, key, decided_at, outcome)
VALUES ('`+paymentAttempt+`', '`+testOwner+`', '`+paymentOrder+`', '`+paymentKey+`', now(), 'paid');
INSERT INTO shop.ledger(id, owner_id, delta, posted_at, source, order_id, attempt_id)
VALUES ('`+paymentMovement+`', '`+testOwner+`', -8000, now(), 'order', '`+paymentOrder+`', '`+paymentAttempt+`');`)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				debitCommitted = true
			}
			return savedPayment, nil
		default:
			t.Fatalf("unexpected payment command: %s %s", order, key)
			return shop.PaymentResult{}, nil
		}
	}
	refused := servePaymentTest(mux, post(paymentOrder, testKey, "{}"))
	expectPaymentJSON(t, refused, 409, `{"error":{"code":"insufficient_funds","retryable":false,"attempt_id":"`+refusedAttempt+`"}}`)
	// Simulate the funded balance before replaying the refusal.
	executeSQL(t, ctx, admin, `UPDATE shop.wallets SET balance = 10000 WHERE owner_id = '`+testOwner+`'`)
	mux = newMux()
	expectPaymentJSON(t, servePaymentTest(mux, post(paymentOrder, testKey, "{ }")), 409, refused.Body.String())
	expectError(t, servePaymentTest(mux, post(secondPaymentOrder, testKey, "{}")), 409, "key_conflict")
	expectError(t, servePaymentTest(mux, post(foreignOrder, testKey, "{}")), 404, "not_found")

	paid := servePaymentTest(mux, post(paymentOrder, paymentKey, "{}"))
	expectPaymentJSON(t, paid, 200, `{"attempt_id":"`+paymentAttempt+`","order_id":"`+paymentOrder+`","status":"paid","amount_cents":"8000","currency":"USD","movement_id":"`+paymentMovement+`"}`)
	expectPaymentJSON(t, servePaymentTest(mux, post(paymentOrder, paymentKey, "{}")), 200, paid.Body.String())
	expectPaymentJSON(t, servePaymentTest(mux, post(paymentOrder, testKey, "{}")), 409, refused.Body.String())
	if calls != 6 {
		t.Fatalf("PayOrder calls = %d, want 6", calls)
	}

	after := getMe()
	if after.OwnerID != testOwner || after.BalanceCents != "2000" || len(after.Orders) != 2 ||
		after.Orders[0] != (orderView{ID: secondPaymentOrder, Number: "222222", Name: "Тестовый заказ", PriceCents: "8000", Currency: "USD", Status: "unpaid"}) ||
		after.Orders[1] != (orderView{ID: paymentOrder, Number: "222221", Name: "Тестовый заказ", PriceCents: "8000", Currency: "USD", Status: "paid"}) ||
		len(after.Movements) != 1 {
		t.Fatalf("unexpected snapshot after debit: %+v", after)
	}
	m := after.Movements[0]
	if m.ID != paymentMovement || m.AmountCents != "-8000" || m.Source != "order" || m.Currency != "USD" ||
		m.OrderID == nil || *m.OrderID != paymentOrder || m.TopupID != nil || m.PaymentID != nil || m.RunID != nil {
		t.Fatalf("unexpected debit: %+v", m)
	}

	command = func(context.Context, string, string, string) (shop.PaymentResult, error) {
		return shop.PaymentResult{AttemptID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa5", Outcome: "already_paid"}, nil
	}
	alreadyPaid := `{"error":{"code":"already_paid","retryable":false,"attempt_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa5"}}`
	for range 2 {
		expectPaymentJSON(t, servePaymentTest(mux, post(paymentOrder, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa6", "{}")), 409, alreadyPaid)
	}

	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("order changed: %w", shop.ErrOrderNotFound), 404, "not_found"},
		{context.DeadlineExceeded, 503, "temporarily_unavailable"},
		{nil, 503, "temporarily_unavailable"}, // Unknown outcome.
	} {
		command = func(context.Context, string, string, string) (shop.PaymentResult, error) {
			return shop.PaymentResult{}, tc.err
		}
		expectError(t, servePaymentTest(mux, post(paymentOrder, paymentKey, "{}")), tc.status, tc.code)
	}
	command = nil
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	expectError(t, servePaymentTest(mux, post(paymentOrder, paymentKey, "{}")), 503, "temporarily_unavailable")
}

func expectPaymentJSON(t *testing.T, w *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if w.Code != status || strings.TrimSpace(w.Body.String()) != strings.TrimSpace(body) ||
		w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("HTTP %d, body %s, expected %d and %s", w.Code, w.Body, status, body)
	}
}
