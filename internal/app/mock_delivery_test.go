package app

import (
	"context"
	"encoding/json"
	"errors"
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
}

// Deliver моделирует ожидание Retry-After в 5Б и отправляет запросы только в httptest.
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

	for attempt := 1; ; attempt++ {
		status, retryAfter, err := send()
		if err != nil {
			return operator.DeliveryResult{}, err
		}
		if status != http.StatusTooManyRequests || attempt == 3 {
			return operator.DeliveryResult{EventID: id, HTTPStatus: &status}, nil
		}
		seconds, err := strconv.Atoi(retryAfter)
		if err != nil || seconds <= 0 {
			return operator.DeliveryResult{}, errors.New("ожидался положительный Retry-After")
		}
		timer := time.NewTimer(time.Duration(seconds) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return operator.DeliveryResult{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// Воспроизводим длинный Retry-After через настоящий HTTP-сервер с общим WriteTimeout.
func TestMockDeliverReturnsResultAfterRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name      string
		throttled int32
	}{
		{"one_retry", 1},
		{"two_retries", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkMockDeliverRetryAfter(t, tc.throttled)
		})
	}
}

func checkMockDeliverRetryAfter(t *testing.T, throttled int32) {
	t.Helper()
	const (
		retryAfter    = 6 * time.Second
		resultTimeout = 16 * time.Second
	)
	var attempts atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) <= throttled {
			w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter/time.Second)))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()

	service := retryingDelivery{endpoint: receiver.URL, client: receiver.Client()}
	service.client.Timeout = time.Second
	handler := mockHandler(func(context.Context) error { return nil }, service, mockConfig{testToken: "test"})
	server := httptest.NewUnstartedServer(handler)
	server.Config.WriteTimeout = httpWriteTimeout
	server.Start()
	defer server.Close()

	client := server.Client()
	client.Timeout = resultTimeout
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
	if err != nil {
		t.Fatalf("контроллер не получил ответ: %v", err)
	}
	defer resp.Body.Close()

	var result operator.DeliveryResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("некорректный JSON при HTTP %d: %v", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || result.EventID != eventID ||
		result.HTTPStatus == nil || *result.HTTPStatus != http.StatusAccepted || result.Error != nil {
		t.Fatalf("неверный результат доставки при HTTP %d: %+v", resp.StatusCode, result)
	}
	if got, want := attempts.Load(), throttled+1; got != want {
		t.Fatalf("ожидалось %d попыток доставки, получено %d", want, got)
	}
	elapsed := time.Since(start)
	if elapsed < time.Duration(throttled)*retryAfter || elapsed > resultTimeout {
		t.Fatalf("результат доставки получен за %s при %d ожиданиях по %s и пределе %s", elapsed, throttled, retryAfter, resultTimeout)
	}
	t.Logf("Получатель вернул %d ответов 429 с Retry-After=%s, затем 202. Контроллер получил 200 через %s", throttled, retryAfter, elapsed.Round(time.Millisecond))
}
