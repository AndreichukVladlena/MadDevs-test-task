package shopapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"maddevs.test/payments/internal/shop"
)

const (
	testOwner = "11111111-1111-4111-8111-111111111111"
	testToken = "buyer-token"
	testKey   = "abbbbbbb-bbbb-4bbb-8bbb-000000000001"
	testTopup = "abbbbbbb-bbbb-4bbb-8bbb-000000000002"
)

type testCommands struct {
	order  func(context.Context, string, string, string, int64) (shop.Order, bool, error)
	create func(context.Context, string, string, int64, string) (string, int, error)
	accept func(context.Context, shop.Delivery, time.Time, time.Time, [32]byte) (bool, error)
}

func (c testCommands) CreateOrder(ctx context.Context, owner, key, name string, cents int64) (shop.Order, bool, error) {
	return c.order(ctx, owner, key, name, cents)
}

func (c testCommands) CreateTopup(ctx context.Context, owner, key string, cents int64, currency string) (string, int, error) {
	return c.create(ctx, owner, key, cents, currency)
}

func (c testCommands) Accept(ctx context.Context, event shop.Delivery, signed, received time.Time, sum [32]byte) (bool, error) {
	return c.accept(ctx, event, signed, received, sum)
}

func buyerRequest(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("X-Demo-Token", testToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", testKey)
	return req
}

func expectError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	want := fmt.Sprintf(`{"error":{"code":%q,"retryable":%t}}`, code, status == 503)
	if w.Code != status || strings.TrimSpace(w.Body.String()) != want || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("HTTP %d, body %s, expected %d and %s", w.Code, w.Body, status, want)
	}
}

func TestBuyerAccessAndRouting(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux, nil, testCommands{}, Config{OwnerID: testOwner, BuyerToken: testToken})
	for _, tc := range []struct {
		method, path, token string
		status              int
		code, allow         string
	}{
		{"GET", "/api/me", "", 401, "unauthorized", ""},
		{"GET", "/api/me?owner_id=other", testToken, 400, "invalid_request", ""},
		{"GET", "/api/topups/" + testTopup, "service-token", 401, "unauthorized", ""},
		{"POST", "/api/topups", "test-token", 401, "unauthorized", ""},
		{"GET", "/api/topups/invalid", testToken, 404, "not_found", ""},
		{"GET", "/api/topups/" + testTopup + "/extra", testToken, 404, "not_found", ""},
		{"GET", "/api/unknown", testToken, 404, "not_found", ""},
		{"GET", "/webhooks/unknown", "", 404, "not_found", ""},
		{"PATCH", "/api/me", testToken, 405, "method_not_allowed", "GET, HEAD"},
		{"GET", "/api/topups", testToken, 405, "method_not_allowed", "POST"},
		{"PUT", "/api/topups/" + testTopup, testToken, 405, "method_not_allowed", "GET, HEAD"},
		{"GET", "/webhooks/mock", "", 405, "method_not_allowed", "POST"},
	} {
		req := buyerRequest(tc.method, tc.path, "")
		req.Header.Del("X-Demo-Token")
		if tc.token != "" {
			req.Header.Set("X-Demo-Token", tc.token)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		expectError(t, w, tc.status, tc.code)
		if got := w.Header().Get("Allow"); got != tc.allow {
			t.Errorf("%s %s Allow = %q, want %q", tc.method, tc.path, got, tc.allow)
		}
	}
	req := buyerRequest("GET", "/api/me", "")
	req.Header.Add("X-Demo-Token", testToken)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	expectError(t, w, 401, "unauthorized")
}

func TestAmount(t *testing.T) {
	valid := map[string]int64{
		"1": 100, "0012,3": 1230, "12.30": 1230, "000.01": 1, "1000000.00": 100000000,
		strings.Repeat("0", 4000) + "0.01": 1,
	}
	for amount, want := range valid {
		if got, ok := parseAmount(amount); !ok || got != want {
			t.Errorf("%q => %d, %t, want %d", amount, got, ok, want)
		}
	}
	for _, amount := range []string{
		"", "0", "000,00", "-1", "+1", "1.001", "1e2", ".50", "1.", "1 000",
		"1,000", " 12", "12\n", "１２", "1000000.01", "1000001", "9223372036854775808", strings.Repeat("9", 4096),
	} {
		if _, ok := parseAmount(amount); ok {
			t.Errorf("accepted invalid amount %q", amount)
		}
	}
}

func TestCreateValidation(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux, nil, testCommands{}, Config{OwnerID: testOwner, BuyerToken: testToken})

	const valid = `{"amount":"12,3","currency":"USD"}`
	for _, tc := range []struct {
		name, body string
		edit       func(*http.Request)
		status     int
		code       string
	}{
		{"missing key", valid, func(r *http.Request) { r.Header.Del("Idempotency-Key") }, 400, "invalid_key"},
		{"duplicate key", valid, func(r *http.Request) { r.Header.Add("Idempotency-Key", testKey) }, 400, "invalid_key"},
		{"uppercase key", valid, func(r *http.Request) { r.Header.Set("Idempotency-Key", strings.ToUpper(testKey)) }, 400, "invalid_key"},
		{"wrong key version", valid, func(r *http.Request) { r.Header.Set("Idempotency-Key", "abbbbbbb-bbbb-1bbb-8bbb-000000000001") }, 400, "invalid_key"},
		{"wrong media type", valid, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, 415, "unsupported_media_type"},
		{"wrong charset", valid, func(r *http.Request) { r.Header.Set("Content-Type", "application/json;charset=iso-8859-1") }, 415, "unsupported_media_type"},
		{"missing field", `{"amount":"12.30"}`, nil, 400, "invalid_request"},
		{"owner injection", `{"amount":"12.30","currency":"USD","owner_id":"other"}`, nil, 400, "invalid_request"},
		{"null", `{"amount":null,"currency":"USD"}`, nil, 400, "invalid_request"},
		{"number", `{"amount":10,"currency":"USD"}`, nil, 400, "invalid_request"},
		{"wrong field case", `{"Amount":"10","currency":"USD"}`, nil, 400, "invalid_request"},
		{"duplicate JSON key", `{"amount":"10","\u0061mount":"11","currency":"USD"}`, nil, 400, "invalid_request"},
		{"trailing JSON", valid + "{}", nil, 400, "invalid_request"},
		{"invalid UTF-8", strings.Replace(valid, "USD", "\xff", 1), nil, 400, "invalid_request"},
		{"oversize", valid + strings.Repeat(" ", maxBodyBytes), nil, 400, "invalid_request"},
		{"out of range", `{"amount":"1000000.01","currency":"USD"}`, nil, 422, "invalid_amount"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := buyerRequest("POST", "/api/topups", tc.body)
			if tc.edit != nil {
				tc.edit(req)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			expectError(t, w, tc.status, tc.code)
		})
	}
}

func TestCreatePassesCurrencyAndMapsCommandErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{shop.ErrInvalidCurrency, 422, "invalid_currency"},
		{shop.ErrInvalidAmount, 422, "invalid_amount"},
		{shop.ErrBalanceLimit, 422, "balance_limit_exceeded"},
		{shop.ErrKeyConflict, 409, "key_conflict"},
		{fmt.Errorf("private database detail"), 503, "temporarily_unavailable"},
		{nil, 503, "temporarily_unavailable"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			mux := http.NewServeMux()
			called := false
			commands := testCommands{create: func(_ context.Context, owner, key string, cents int64, currency string) (string, int, error) {
				called = true
				if owner != testOwner || key != testKey || cents != 1230 || currency != "EUR" {
					t.Fatalf("unexpected command parameters %s %s %d %s", owner, key, cents, currency)
				}
				if tc.err == nil {
					return testTopup, 204, nil
				}
				return "", 0, fmt.Errorf("wrapped: %w", tc.err)
			}}
			Register(mux, nil, commands, Config{OwnerID: testOwner, BuyerToken: testToken})
			req := buyerRequest("POST", "/api/topups", `{"amount":"00012,3","currency":"EUR"}`)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			expectError(t, w, tc.status, tc.code)
			if !called || w.Header().Get("Location") != "" {
				t.Fatal("expected command execution without Location on failure")
			}
		})
	}
}

func TestCreateOrder(t *testing.T) {
	mux := http.NewServeMux()
	commands := testCommands{order: func(_ context.Context, owner, key, name string, cents int64) (shop.Order, bool, error) {
		if owner != testOwner || key != testKey || name != "Наушники" || cents != 1230 {
			t.Fatal("wrong order command")
		}
		return shop.Order{ID: paymentOrder, Number: "222221", Name: name, PriceCents: cents, Status: "unpaid"}, true, nil
	}}
	Register(mux, nil, commands, Config{OwnerID: testOwner, BuyerToken: testToken})
	const path = "/api/orders"
	const valid = `{"name":" Наушники ","price":"12,3"}`
	post := func(body string) *http.Request { return buyerRequest("POST", path, body) }
	for _, body := range []string{
		`{}`, `{"name":"A","price":1}`, `{"name":"A","price":"1","name":"B"}`,
		`{"name":"A","price":"1","owner_id":"other"}`, valid + "{}",
	} {
		expectError(t, servePaymentTest(mux, post(body)), 400, "invalid_request")
	}
	for _, name := range []string{`\u0000`, `\u202eA`, `\ud800`, "  ", "\u200b\u200d", "\u0301", strings.Repeat("я", 121)} {
		expectError(t, servePaymentTest(mux, post(`{"name":"`+name+`","price":"1"}`)), 422, "invalid_name")
	}
	req := post(valid)
	req.Header.Add("Idempotency-Key", testKey)
	expectError(t, servePaymentTest(mux, req), 400, "invalid_key")
	req = post(valid)
	req.Header.Del("Content-Type")
	expectError(t, servePaymentTest(mux, req), 415, "unsupported_media_type")
	expectError(t, servePaymentTest(mux, buyerRequest("POST", path+"?owner_id=other", valid)), 400, "invalid_request")
	w := servePaymentTest(mux, post(valid))
	var order orderView
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &order) != nil || order.ID != paymentOrder ||
		order.Number != "222221" || order.Name != "Наушники" || order.PriceCents != "1230" ||
		order.Currency != "USD" || order.Status != "unpaid" {
		t.Fatalf("unexpected order response %d %s", w.Code, w.Body)
	}
}
