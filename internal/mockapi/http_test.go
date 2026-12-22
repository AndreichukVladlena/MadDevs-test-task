package mockapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"maddevs.test/payments/internal/operator"
)

const (
	topup       = "11111111-1111-4111-8111-111111111111"
	owner       = "22222222-2222-4222-8222-222222222222"
	paymentID   = "33333333-3333-4333-8333-333333333333"
	eventID     = "44444444-4444-4444-8444-444444444444"
	createBody  = `{"topup_id":"` + topup + `","owner_id":"` + owner + `","amount_cents":"100","currency":"USD"}`
	lookupBody  = `{"topup_ids":["` + topup + `"]}`
	statusPath  = "/test/payments/" + paymentID + "/status"
	deliverPath = "/test/events/" + eventID + "/deliver"
	profile     = `{"create_reply":"%s","lookup":"%s","after_batches":%d,"retry_after_seconds":%s,"delivery_retry":%t}`
)

type fakeService struct {
	operator.Service
	create  func(context.Context, operator.CreateRequest) (operator.Payment, bool, error)
	lookup  func(context.Context, []string) (operator.LookupResult, error)
	status  func(string, string, string, bool) (operator.StatusResult, error)
	deliver func(string, bool, bool) (operator.DeliveryResult, error)
}

func (s fakeService) Create(ctx context.Context, req operator.CreateRequest) (operator.Payment, bool, error) {
	return s.create(ctx, req)
}

func (s fakeService) Lookup(ctx context.Context, ids []string) (operator.LookupResult, error) {
	return s.lookup(ctx, ids)
}

func (s fakeService) SetStatus(_ context.Context, id, status, delivery string, retry bool) (operator.StatusResult, error) {
	return s.status(id, status, delivery, retry)
}

func (s fakeService) Deliver(_ context.Context, id string, copy, retry bool) (operator.DeliveryResult, error) {
	return s.deliver(id, copy, retry)
}

func newMux(service operator.Service, testToken string) *http.ServeMux {
	mux := http.NewServeMux()
	Register(mux, service, "service", testToken)
	return mux
}

func request(method, path, body, token string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	r.Header.Set("X-Demo-Token", token)
	if path == "/payments" {
		r.Header.Set("Idempotency-Key", topup)
	}
	return r
}

func call(h http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request(method, path, body, token))
	return w
}

func checkError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	want := fmt.Sprintf(`{"error":{"code":%q,"retryable":%t}}`, code, status == 429 || status == 503)
	if w.Code != status || strings.TrimSpace(w.Body.String()) != want || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("ответ %d %q, ожидается %d %s", w.Code, w.Body, status, want)
	}
}

func TestValidation(t *testing.T) {
	h := newMux(fakeService{}, "controller")
	for _, tc := range []struct {
		path, body, token string
		want              int
		code              string
	}{
		{"/payments", createBody, "", 401, "unauthorized"},
		{"/payments", createBody, "controller", 403, "forbidden"},
		{statusPath, "{}", "service", 403, "forbidden"},
		{"/payments", createBody + " {}", "service", 400, "invalid_request"},
		{"/payments", strings.Replace(createBody, `"currency":`, `"Currency":`, 1), "service", 400, "invalid_request"},
		{"/payments", strings.Replace(createBody, `"USD"`, `"USD","currenc\u0079":"USD"`, 1), "service", 400, "invalid_request"},
		{"/payments", strings.Replace(createBody, `"100"`, "100", 1), "service", 400, "invalid_request"},
		{"/payments", strings.Replace(createBody, owner, "invalid", 1), "service", 400, "invalid_request"},
		{"/payments", strings.Replace(createBody, topup, owner, 1), "service", 400, "invalid_key"},
		{"/payments", strings.Repeat(" ", 8193) + createBody, "service", 400, "invalid_request"},
		{"/payments/lookup", `{"topup_ids":[]}`, "service", 422, "invalid_batch"},
		{"/payments/lookup", `{"topup_ids":["` + topup + `","` + topup + `"]}`, "service", 422, "invalid_batch"},
		{"/payments/lookup", `{"topup_ids":null}`, "service", 400, "invalid_request"},
		{"/payments/lookup", `{"topup_ids":[null]}`, "service", 422, "invalid_batch"},
		{statusPath, `{"status":"unknown","delivery":"send"}`, "controller", 422, "invalid_event"},
		{deliverPath, `{"new_event_id":false}`, "controller", 400, "invalid_request"},
		{deliverPath, `{"new_event_id":false,"retry":null}`, "controller", 400, "invalid_request"},
	} {
		checkError(t, call(h, "POST", tc.path, tc.body, tc.token), tc.want, tc.code)
	}
	for _, tc := range []struct {
		header, value string
		want          int
		code          string
	}{
		{"X-Demo-Token", "service", 401, "unauthorized"},
		{"Idempotency-Key", topup, 400, "invalid_key"},
		{"Content-Type", "text/plain", 415, "unsupported_media_type"},
	} {
		r := request("POST", "/payments", createBody, "service")
		r.Header.Add(tc.header, tc.value)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		checkError(t, w, tc.want, tc.code)
	}
	checkError(t, call(h, "GET", "/payments", "", ""), 405, "method_not_allowed")
	for _, body := range []string{fmt.Sprintf(profile, "unknown", "normal", 0, "null", true),
		fmt.Sprintf(profile, "normal", "normal", -1, "null", true),
		fmt.Sprintf(profile, "normal", "normal", 1, "-5", true),
		fmt.Sprintf(profile, "normal", "normal", 1, "1.5", true),
		strings.Replace(fmt.Sprintf(profile, "normal", "normal", 0, "null", true), `,"retry_after_seconds":null`, "", 1)} {
		checkError(t, call(h, "PUT", "/test/faults", body, "controller"), 400, "invalid_request")
	}
}

func TestCreate(t *testing.T) {
	payment := operator.Payment{PaymentID: paymentID, TopupID: topup, OwnerID: owner, AmountCents: "100", Currency: "USD",
		Status: "pending", UpdatedAt: time.Date(2026, 1, 1, 2, 0, 0, 0, time.FixedZone("local", 7200))}
	created := false
	h := newMux(fakeService{
		create: func(_ context.Context, req operator.CreateRequest) (operator.Payment, bool, error) {
			if req.AmountCents != payment.AmountCents || req.OwnerID != owner || req.Currency != "USD" || req.TopupID != topup {
				return operator.Payment{}, false, operator.ErrKeyConflict
			}
			first := !created
			created = true
			return payment, first, nil
		},
		lookup: func(_ context.Context, ids []string) (operator.LookupResult, error) {
			if len(ids) != 1 || ids[0] != topup {
				t.Fatalf("неожиданный поиск: %v", ids)
			}
			if !created {
				return operator.LookupResult{Absent: ids}, nil
			}
			return operator.LookupResult{Payments: []operator.Payment{payment}}, nil
		},
	}, "controller")
	badAmount := strings.Replace(createBody, `"100"`, `"0100"`, 1)
	badCurrency := strings.Replace(createBody, `"USD"`, `"EUR"`, 1)
	checkError(t, call(h, "POST", "/payments", badAmount, "service"), 422, "invalid_amount")
	checkError(t, call(h, "POST", "/payments", badCurrency, "service"), 422, "invalid_currency")
	for _, want := range []int{201, 200} {
		w := call(h, "POST", "/payments", createBody, "service")
		var got operator.Payment
		if w.Code != want || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.PaymentID != paymentID ||
			got.Status != payment.Status || !strings.Contains(w.Body.String(), "2026-01-01T00:00:00Z") {
			t.Fatalf("ответ повторного создания: %d %s", w.Code, w.Body)
		}
		payment.Status = "succeeded"
	}
	for _, body := range []string{strings.Replace(createBody, `"100"`, `"101"`, 1), badCurrency} {
		checkError(t, call(h, "POST", "/payments", body, "service"), 409, "key_conflict")
	}
}

func TestController(t *testing.T) {
	var statuses, deliveries int
	h := newMux(fakeService{
		status: func(id, status, delivery string, retry bool) (operator.StatusResult, error) {
			if id != paymentID || status != "succeeded" || delivery != "hold" || retry != (statuses == 0) {
				t.Fatal("неверные параметры смены статуса")
			}
			statuses++
			return operator.StatusResult{Payment: operator.Payment{PaymentID: id, Status: status}, EventID: eventID}, nil
		},
		deliver: func(id string, copy, retry bool) (operator.DeliveryResult, error) {
			if id != eventID || !copy || !retry {
				t.Fatal("неверные параметры доставки")
			}
			deliveries++
			return operator.DeliveryResult{EventID: "55555555-5555-4555-8555-555555555555", HTTPStatus: new(202)}, nil
		},
	}, "controller")
	for _, retry := range []bool{true, false} {
		if !retry {
			body := fmt.Sprintf(profile, "normal", "normal", 0, "null", false)
			w := call(h, "PUT", "/test/faults", body, "controller")
			if w.Code != 200 || strings.TrimSpace(w.Body.String()) != body {
				t.Fatalf("ответ замены профиля: %d %s", w.Code, w.Body)
			}
		}
		w := call(h, "POST", statusPath, `{"status":"succeeded","delivery":"hold"}`, "controller")
		if w.Code != 200 || !strings.Contains(w.Body.String(), eventID) {
			t.Fatalf("ответ смены статуса: %d %s", w.Code, w.Body)
		}
	}
	w := call(h, "POST", deliverPath, `{"new_event_id":true,"retry":true}`, "controller")
	if w.Code != 200 || deliveries != 1 || !strings.Contains(w.Body.String(), `"http_status":202,"error":null`) {
		t.Fatalf("ответ доставки: %d %s", w.Code, w.Body)
	}
}

func TestServiceErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
		code string
	}{
		{operator.ErrNotFound, 404, "not_found"},
		{operator.ErrKeyConflict, 409, "key_conflict"},
		{operator.ErrFinalStateConflict, 409, "final_state_conflict"},
		{operator.ErrInvalidTransition, 422, "invalid_event"},
		{errors.New("private details"), 503, "temporarily_unavailable"},
	} {
		h := newMux(fakeService{status: func(string, string, string, bool) (operator.StatusResult, error) {
			return operator.StatusResult{}, fmt.Errorf("private details: %w", tc.err)
		}}, "controller")
		checkError(t, call(h, "POST", statusPath, `{"status":"authorized","delivery":"send"}`, "controller"), tc.want, tc.code)
	}
}
