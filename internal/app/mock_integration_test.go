package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"

	"maddevs.test/payments/internal/operator"
)

// Оба HTTP-сервера локальны. Платёж, очередь и байты события хранятся в PostgreSQL.
func TestMockPaymentDelivery(t *testing.T) {
	if os.Getenv("OPERATOR_TEST_DB") != "1" {
		t.Skip("отдельный стенд запускает sh scripts/test-operator.sh")
	}
	cfg, err := loadConfig([]string{"mock"})
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*cfg.db)
	defer db.Close()
	key := bytes.Repeat([]byte{0xab}, 32)
	var calls atomic.Int32
	var first atomic.Value
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(r.Header.Get("X-Mock-Timestamp") + "."))
		mac.Write(body)
		if err != nil || r.Header.Get("X-Mock-Signature") != "v1="+hex.EncodeToString(mac.Sum(nil)) {
			t.Error("неверная подпись")
		}
		n := calls.Add(1)
		if n == 1 {
			first.Store(body)
			w.WriteHeader(503)
			return
		}
		if !bytes.Equal(body, first.Load().([]byte)) {
			t.Error("изменились байты исходного события")
		}
		if n == 2 {
			w.WriteHeader(202)
			return
		}
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(429)
	}))
	defer receiver.Close()

	op := operator.New(db, receiver.URL, key)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- op.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	server := httptest.NewServer(mockHandler(tableCheck(db, cfg.probe), op, mockConfig{serviceToken: "service", testToken: "test"}))
	defer server.Close()
	client := server.Client()
	client.Timeout = 4 * time.Second
	const id = "bbbbbbbb-bbbb-4bbb-8bbb-000000000001"
	post := func(path, token, body string, code int, out any) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Demo-Token", token)
		if path == "/payments" {
			req.Header.Set("Idempotency-Key", id)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != code {
			t.Fatalf("%s: HTTP %d", path, resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	var p operator.Payment
	post("/payments", "service", `{"topup_id":"`+id+`","owner_id":"11111111-1111-4111-8111-111111111111","currency":"USD","amount_cents":"2000"}`, 201, &p)
	var s operator.StatusResult
	post("/test/payments/"+p.PaymentID+"/status", "test", `{"status":"succeeded","delivery":"send"}`, 200, &s)
	deadline := time.Now().Add(4 * time.Second)
	for {
		var delivered bool
		err := db.QueryRow("SELECT delivery_state='delivered' AND tries=2 FROM mock.mock_events WHERE event_id=$1", s.EventID).Scan(&delivered)
		if err != nil {
			t.Fatal(err)
		}
		if delivered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("нет подтверждения второй попытки")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var result operator.DeliveryResult
	post("/test/events/"+s.EventID+"/deliver", "test", `{"new_event_id":false,"retry":true}`, 200, &result)
	if calls.Load() != 3 || result.EventID != s.EventID || result.HTTPStatus == nil || *result.HTTPStatus != 429 || result.Error == nil || *result.Error != "http_429" {
		t.Fatalf("повтор с задержкой вне бюджета команды: %+v", result)
	}
}
