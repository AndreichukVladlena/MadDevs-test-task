package mockapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"maddevs.test/payments/internal/operator"
)

func updateFaults(t *testing.T, h http.Handler, create, lookup string, after int, retryAfter string) {
	t.Helper()
	w := call(h, "PUT", "/test/faults", fmt.Sprintf(profile, create, lookup, after, retryAfter, true), "controller")
	if w.Code != 200 {
		t.Fatalf("профиль: %d %s", w.Code, w.Body)
	}
}

func TestLookupFaults(t *testing.T) {
	second := "55555555-5555-4555-8555-555555555555"
	body := `{"topup_ids":["` + topup + `","` + second + `"]}`
	calls := 0
	h := newMux(fakeService{lookup: func(_ context.Context, ids []string) (operator.LookupResult, error) {
		calls++
		if len(ids) != 2 || ids[0] != topup || ids[1] != second {
			t.Fatalf("неожиданный запрос: %v", ids)
		}
		if calls == 1 {
			return operator.LookupResult{}, fmt.Errorf("ошибка чтения")
		}
		if calls == 3 {
			return operator.LookupResult{Payments: []operator.Payment{{TopupID: second}}, Absent: ids[:1]}, nil
		}
		return operator.LookupResult{Absent: ids}, nil
	}}, "controller")
	updateFaults(t, h, "normal", "limited", 1, "7")
	checkError(t, call(h, "POST", "/payments/lookup", body, "service"), 503, "temporarily_unavailable")
	if w := call(h, "POST", "/payments/lookup", body, "service"); w.Code != 200 || !strings.Contains(w.Body.String(), second) {
		t.Fatalf("успешная партия: %d %s", w.Code, w.Body)
	}
	w := call(h, "POST", "/payments/lookup", body, "service")
	checkError(t, w, 429, "rate_limited")
	if w.Header().Get("Retry-After") != "7" || calls != 2 {
		t.Fatal("ограничение не остановило чтение или потеряло Retry-After")
	}
	updateFaults(t, h, "normal", "omit_last", 0, "null")
	for range 2 {
		w = call(h, "POST", "/payments/lookup", body, "service")
		if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"payments":[],"absent":["`+topup+`"]}` {
			t.Fatalf("неполная партия: %d %s", w.Code, w.Body)
		}
	}
	updateFaults(t, h, "normal", "unavailable", 1, "0")
	if w = call(h, "POST", "/payments/lookup", body, "service"); w.Code != 200 {
		t.Fatal("счётчик не сброшен")
	}
	w = call(h, "POST", "/payments/lookup", body, "service")
	checkError(t, w, 503, "temporarily_unavailable")
	if w.Header().Get("Retry-After") != "0" || calls != 5 {
		t.Fatal("неверный ответ при недоступности")
	}

	updateFaults(t, h, "normal", "timeout", 0, "null")
	server := httptest.NewServer(h)
	defer server.Close()
	client := server.Client()
	client.Timeout = 100 * time.Millisecond
	r, err := http.NewRequest("POST", server.URL+"/payments/lookup", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header = request("POST", "/payments/lookup", body, "service").Header
	if resp, err := client.Do(r); err == nil {
		resp.Body.Close()
		t.Fatal("ответ получен раньше клиентского таймаута")
	}
}

func TestCreateResponseFaults(t *testing.T) {
	committed := make(chan struct{}, 2)
	h := newMux(fakeService{create: func(context.Context, operator.CreateRequest) (operator.Payment, bool, error) {
		committed <- struct{}{}
		return operator.Payment{PaymentID: paymentID}, true, nil
	}}, "controller")
	updateFaults(t, h, "disconnect", "normal", 0, "null")
	server := httptest.NewServer(h)
	defer server.Close()
	client := server.Client()
	client.Timeout = time.Second
	r, err := http.NewRequest("POST", server.URL+"/payments", strings.NewReader(createBody))
	if err != nil {
		t.Fatal(err)
	}
	r.Header = request("POST", "/payments", createBody, "service").Header
	if resp, err := client.Do(r); err == nil {
		resp.Body.Close()
		t.Fatal("при обрыве пришёл HTTP-ответ")
	}
	select {
	case <-committed:
	default:
		t.Fatal("обрыв до фиксации платежа")
	}

	updateFaults(t, h, "wait", "normal", 0, "null")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- call(h, "POST", "/payments", createBody, "service") }()
	select {
	case <-committed:
	case <-time.After(time.Second):
		t.Fatal("удержание до фиксации платежа")
	}
	select {
	case <-done:
		t.Fatal("ответ не удержан")
	case <-time.After(30 * time.Millisecond):
	}
	updateFaults(t, h, "disconnect", "normal", 0, "null")
	select {
	case <-done:
		t.Fatal("смена на disconnect освободила удержанный ответ")
	default:
	}
	updateFaults(t, h, "normal", "normal", 0, "null")
	select {
	case w := <-done:
		if w.Code != 201 {
			t.Fatalf("ответ после снятия ожидания: %d", w.Code)
		}
	case <-time.After(time.Second):
		t.Fatal("смена на normal не освободила ответ")
	}
}

func TestFaultStateConcurrentReplacement(t *testing.T) {
	s := newFaultState()
	s.replace(&faultProfile{Lookup: "limited", AfterBatches: 1})
	old, _ := s.lookupAction(context.Background())
	s.replace(&faultProfile{Lookup: "limited", AfterBatches: 1})
	s.completeLookup(old, true)
	if _, mode := s.lookupAction(context.Background()); mode != "normal" {
		t.Fatal("завершение старого запроса изменило новый счётчик")
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			for range 10 {
				s.replace(&faultProfile{CreateReply: "normal", Lookup: "limited", AfterBatches: 1})
				s.createAction()
				p, mode := s.lookupAction(context.Background())
				if mode == "normal" {
					s.completeLookup(p, true)
				}
				s.deliveryRetry()
			}
		})
	}
	wg.Wait()
}
