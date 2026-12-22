package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"maddevs.test/payments/internal/operator"
)

type retryingDelivery struct {
	operator.Service
	endpoint string
	client   *http.Client
	result   chan int
}

// Deliver моделирует ожидание Retry-After в 5Б и отправляет оба запроса только в httptest.
func (s retryingDelivery) Deliver(ctx context.Context, id string, newEventID, retry bool) (operator.DeliveryResult, error) {
	if newEventID || !retry {
		return operator.DeliveryResult{}, errors.New("ожидалась повторная доставка исходного события")
	}
	send := func() (int, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, nil)
		if err != nil {
			return 0, "", err
		}
		resp, err := s.client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Retry-After"), nil
	}

	status, retryAfter, err := send()
	if err != nil {
		return operator.DeliveryResult{}, err
	}
	seconds, err := strconv.Atoi(retryAfter)
	if status != http.StatusTooManyRequests || err != nil || seconds <= 0 {
		return operator.DeliveryResult{}, errors.New("ожидались 429 и Retry-After")
	}
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return operator.DeliveryResult{}, ctx.Err()
	case <-timer.C:
	}
	status, _, err = send()
	if err != nil {
		return operator.DeliveryResult{}, err
	}
	s.result <- status
	return operator.DeliveryResult{EventID: id, HTTPStatus: &status}, nil
}

// При интеграции с 5Б проверяем вместе сроки записи HTTP и синхронной доставки.
// Пока ожидание Retry-After переживает WriteTimeout, отправка завершается, а контроллер получает EOF.
func TestMockDeliverRetryAfterExceedsHTTPWriteTimeout(t *testing.T) {
	var attempts atomic.Int32
	retryAfter := httpWriteTimeout/time.Second + 1
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set("Retry-After", strconv.FormatInt(int64(retryAfter), 10))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()

	service := retryingDelivery{endpoint: receiver.URL, client: receiver.Client(), result: make(chan int, 1)}
	service.client.Timeout = time.Second
	handler := mockHandler(func(context.Context) error { return nil }, service, mockConfig{testToken: "test"})
	server := httptest.NewUnstartedServer(handler)
	server.Config.WriteTimeout = httpWriteTimeout
	server.Start()
	defer server.Close()

	client := server.Client()
	client.Timeout = time.Duration(retryAfter)*time.Second + 5*time.Second
	const eventID = "44444444-4444-4444-8444-444444444444"
	body := strings.NewReader(`{"new_event_id":false,"retry":true}`)
	req, err := http.NewRequest(http.MethodPost, server.URL+"/test/events/"+eventID+"/deliver", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Demo-Token", "test")

	start := time.Now()
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("контроллер получил HTTP %d, ожидался EOF", resp.StatusCode)
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("ожидался EOF от сервера, получено %v", err)
	}
	select {
	case status := <-service.result:
		if status != http.StatusAccepted || attempts.Load() != 2 {
			t.Fatalf("доставка завершилась со статусом %d после %d попыток", status, attempts.Load())
		}
	default:
		t.Fatal("контроллер потерял ответ до завершения повторной доставки")
	}
	t.Logf("WriteTimeout=%s, Retry-After=%d с: получатель вернул 429 и 202, контроллер получил EOF через %s", httpWriteTimeout, retryAfter, time.Since(start).Round(time.Millisecond))
}
