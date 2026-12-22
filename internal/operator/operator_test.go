package operator

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	if os.Getenv("OPERATOR_TEST_DB") != "1" {
		t.Skip("отдельный стенд запускает sh scripts/test-operator.sh")
	}
	cfg, err := pgx.ParseConfig("sslmode=disable connect_timeout=2")
	if err != nil || cfg.User != "mock_app" {
		t.Fatal("нужны параметры подключения mock_app")
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(10)
	var role string
	if err := db.QueryRow("SELECT current_user").Scan(&role); err != nil || role != "mock_app" {
		t.Fatal("не удалось подключиться под ролью mock_app")
	}
	return db
}

func request(n int) CreateRequest {
	return CreateRequest{
		TopupID:     fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", n),
		OwnerID:     "11111111-1111-4111-8111-111111111111",
		AmountCents: "10000", Currency: "USD",
	}
}

func create(t *testing.T, o *Operator, n int) Payment {
	t.Helper()
	p, created, err := o.Create(t.Context(), request(n))
	if err != nil || !created || p.Status != "pending" || p.PaymentID == "" || p.UpdatedAt.Location() != time.UTC {
		t.Fatalf("создание %d, created=%v, ошибка %v", n, created, err)
	}
	return p
}

func status(t *testing.T, o *Operator, p Payment, state, mode string, retry bool) StatusResult {
	t.Helper()
	res, err := o.SetStatus(t.Context(), p.PaymentID, state, mode, retry)
	if err != nil || res.EventID == "" || res.Payment.Status != state {
		t.Fatalf("смена статуса на %s, ошибка %v", state, err)
	}
	return res
}

func TestPayment(t *testing.T) {
	db := testDB(t)
	o := New(db, "", nil)
	ctx := t.Context()
	req := request(1)
	const count = 16
	var wg sync.WaitGroup
	type creation struct {
		payment Payment
		created bool
		err     error
	}
	var results [count]creation
	start := make(chan struct{})
	for i := range results {
		wg.Go(func() {
			<-start
			r := &results[i]
			r.payment, r.created, r.err = o.Create(ctx, req)
		})
	}
	close(start)
	wg.Wait()
	p := results[0].payment
	inserted := 0
	for _, r := range results {
		if r.err != nil || r.payment != p || p.Status != "pending" {
			t.Fatalf("конкурентное создание: %v", r.err)
		}
		if r.created {
			inserted++
		}
	}
	if inserted != 1 {
		t.Fatalf("создано %d платежей", inserted)
	}
	for i := range 3 {
		changed := req
		switch i {
		case 0:
			changed.AmountCents = "1"
		case 1:
			changed.OwnerID = request(2).TopupID
		case 2:
			changed.Currency = "EUR"
		}
		if _, _, err := o.Create(ctx, changed); err != ErrKeyConflict {
			t.Fatalf("проверка параметров %d: %v", i, err)
		}
	}
	pending := status(t, o, p, "pending", "send", true)
	if pending.Payment != p || pending != status(t, o, p, "pending", "drop", false) {
		t.Fatal("неоднозначный повтор pending")
	}
	if _, err := o.SetStatus(ctx, p.PaymentID, "authorized", "invalid", false); err == nil {
		t.Fatal("ожидался отказ вставки события")
	}
	if current, created, err := o.Create(ctx, req); err != nil || created || current != p {
		t.Fatal("смена статуса не откатилась")
	}
	var events [count]StatusResult
	for i := range events {
		wg.Go(func() {
			r, err := o.SetStatus(ctx, p.PaymentID, "authorized", "hold", true)
			if err != nil {
				t.Error(err)
			}
			events[i] = r
		})
	}
	wg.Wait()
	for _, r := range events {
		if r != events[0] || r.EventID == "" || r.EventID == pending.EventID {
			t.Fatal("повторы статуса вернули разные события")
		}
	}
	if _, err := o.SetStatus(ctx, p.PaymentID, "pending", "hold", true); err != ErrInvalidTransition {
		t.Fatal(err)
	}
	final := status(t, o, p, "succeeded", "drop", false)
	if status(t, o, p, "succeeded", "send", true) != final {
		t.Fatal("повтор финала изменил событие")
	}
	if _, err := o.SetStatus(ctx, p.PaymentID, "failed", "send", true); err != ErrFinalStateConflict {
		t.Fatal(err)
	}
	if _, err := o.SetStatus(ctx, req.TopupID, "failed", "send", true); err != ErrNotFound {
		t.Fatal(err)
	}
	if current, created, err := o.Create(ctx, req); err != nil || created || current != final.Payment {
		t.Fatal("повтор создания не вернул текущий платёж")
	}
	var total, dropped int
	if err := db.QueryRow(`SELECT count(*),count(*) FILTER(WHERE delivery_state='dropped' AND tries=0 AND max_tries=0 AND next_try_at IS NULL)
 FROM mock.mock_events WHERE payment_id=$1`, p.PaymentID).Scan(&total, &dropped); err != nil || total != 3 || dropped != 3 {
		t.Fatal(total, dropped, err)
	}
	if _, err := db.Exec("UPDATE mock.mock_events SET body=body WHERE event_id=$1", final.EventID); err == nil {
		t.Fatal("роль может изменить снимок")
	}
}

func TestLookup(t *testing.T) {
	o := New(testDB(t), "", nil)
	ctx := t.Context()
	var ids []string
	for i := range 25 {
		ids = append(ids, request(100+i).TopupID)
	}
	for _, batch := range [][]string{nil, {ids[0], ids[0]}, append(slices.Clone(ids), request(125).TopupID)} {
		if _, err := o.Lookup(ctx, batch); err == nil {
			t.Fatal("принята неверная партия")
		}
	}
	res, err := o.Lookup(ctx, ids)
	if err != nil || res.Payments == nil || len(res.Payments) != 0 || !slices.Equal(res.Absent, ids) {
		t.Fatal("пустая база", err)
	}
	p := create(t, o, 100)
	res, err = o.Lookup(ctx, ids)
	if err != nil || !slices.Equal(res.Payments, []Payment{p}) || !slices.Equal(res.Absent, ids[1:]) {
		t.Fatal("смешанная партия", err)
	}
	res, err = o.Lookup(ctx, ids[:1])
	if err != nil || res.Absent == nil || len(res.Absent) != 0 || !slices.Equal(res.Payments, []Payment{p}) {
		t.Fatal("одиночный поиск", err)
	}
}

func TestDeliver(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	calls := make(chan []byte, 10)
	key := testKey()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := checkRequest(t, r, key)
		calls <- body
		var saved []byte
		var s snapshot
		if json.Unmarshal(body, &s) != nil || db.QueryRow("SELECT body FROM mock.mock_events WHERE event_id=$1", s.EventID).Scan(&saved) != nil || !bytes.Equal(saved, body) {
			t.Error("снимок не зафиксирован до отправки")
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	db.SetMaxOpenConns(1)
	o := New(db, server.URL, key)
	p := create(t, o, 2)
	original := status(t, o, p, "authorized", "hold", true)
	status(t, o, p, "failed", "drop", true)
	if _, err := o.Deliver(ctx, p.PaymentID, true, true); err != ErrNotFound {
		t.Fatal(err)
	}
	deliver := func(id string, copyID bool) (string, []byte) {
		t.Helper()
		res, err := o.Deliver(ctx, id, copyID, false)
		if err != nil || res.Error != nil || res.HTTPStatus == nil || *res.HTTPStatus != 202 || (res.EventID == id) == copyID || len(calls) != 1 {
			t.Fatalf("доставка %v, %v", res, err)
		}
		return res.EventID, <-calls
	}
	_, body := deliver(original.EventID, false)
	_, again := deliver(original.EventID, false)
	copyID, copyBody := deliver(original.EventID, true)
	_, copyAgain := deliver(copyID, false)
	var snap snapshot
	if !bytes.Equal(body, again) || !bytes.Equal(copyBody, copyAgain) || !bytes.Equal(bytes.Replace(body, []byte(original.EventID), []byte(copyID), 1), copyBody) ||
		json.Unmarshal(body, &snap) != nil || snap.Payment != original.Payment || snap.OccurredAt != original.Payment.UpdatedAt {
		t.Fatal("повреждён исходный снимок или копия")
	}
	var held bool
	if err := db.QueryRow("SELECT is_copy AND mode='hold' AND tries=0 FROM mock.mock_events WHERE event_id=$1", copyID).Scan(&held); err != nil || !held {
		t.Fatal("неверный режим копии", err)
	}
}

func startWorker(t *testing.T, o *Operator) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- o.Run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("отправитель не остановился")
		}
	})
	t.Cleanup(stop)
	return stop
}

func awaitState(t *testing.T, db *sql.DB, id, state string, tries int, reason string) time.Time {
	t.Helper()
	until := time.Now().Add(6 * time.Second)
	for {
		var actual, stop string
		var count int
		var next sql.NullTime
		err := db.QueryRow(`SELECT delivery_state,tries,coalesce(stop_reason,''),next_try_at FROM mock.mock_events WHERE event_id=$1`, id).Scan(&actual, &count, &stop, &next)
		if err != nil {
			t.Fatal(err)
		}
		if actual == state && count == tries && stop == reason && next.Valid == (state == "waiting") {
			return next.Time
		}
		if time.Now().After(until) {
			t.Fatalf("доставка %s, получили %s %d %s", id, actual, count, stop)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRestart(t *testing.T) {
	db := testDB(t)
	o := New(db, "", nil)
	lost := status(t, o, create(t, o, 3), "failed", "send", false)
	first, err := o.claim(t.Context())
	if err != nil || first.id != lost.EventID || first.limit != 1 {
		t.Fatal("списание единственной попытки", err)
	}
	next := awaitState(t, db, first.id, "waiting", 1, "")
	if time.Until(next) < time.Second {
		t.Fatal("не зарезервировано время на вызов и паузу")
	}
	retry := status(t, o, create(t, o, 4), "succeeded", "send", true)
	key := testKey()
	calls := make(chan time.Time, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var s snapshot
		if json.Unmarshal(checkRequest(t, r, key), &s) != nil || s.EventID != retry.EventID {
			t.Error("незапланированная отправка")
		}
		calls <- time.Now()
		if len(calls) == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(429)
		} else {
			w.WriteHeader(200)
		}
	}))
	defer server.Close()
	stop := startWorker(t, New(db, server.URL, key))
	awaitState(t, db, first.id, "dropped", 1, "last_attempt_unconfirmed")
	// Перед запросом тоже был waiting. Ждём записи более длинного Retry-After.
	deadline := time.Now().Add(time.Second)
	for {
		next = awaitState(t, db, retry.EventID, "waiting", 1, "")
		if time.Until(next) > 1500*time.Millisecond {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("срок Retry-After не сохранён")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	stop = startWorker(t, New(db, server.URL, key))
	awaitState(t, db, retry.EventID, "delivered", 2, "")
	stop()
	if len(calls) != 2 {
		t.Fatal("неверное количество вызовов", len(calls))
	}
	before, after := <-calls, <-calls
	if after.Sub(before) < 2*time.Second || after.Before(next) {
		t.Fatal("ранний повтор после рестарта")
	}
}

// Первый вызов прерывается после получения тела сервером, до ответа.
// Новый отправитель должен дождаться срока и использовать остаток бюджета.
func TestInterruptedRequest(t *testing.T) {
	db := testDB(t)
	db.SetMaxOpenConns(1)
	key := testKey()
	calls := make(chan []byte, 4)
	var n atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := checkRequest(t, r, key)
		count := n.Add(1)
		calls <- body
		if count == 1 {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(503)
	}))
	defer server.Close()
	o := New(db, server.URL, key)
	p := create(t, o, 20)
	s := status(t, o, p, "authorized", "send", true)
	stop := startWorker(t, o)
	var original []byte
	select {
	case original = <-calls:
	case <-time.After(3 * time.Second):
		t.Fatal("первая попытка не началась")
	}
	stop()
	next := awaitState(t, db, s.EventID, "waiting", 1, "")
	status(t, o, p, "succeeded", "hold", false)
	stop = startWorker(t, New(db, server.URL, key))
	select {
	case b := <-calls:
		if time.Now().Before(next) || !bytes.Equal(b, original) {
			t.Fatal("ранняя отправка или изменённый снимок")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("нет отправки после перезапуска")
	}
	awaitState(t, db, s.EventID, "dropped", 3, "http_503")
	stop()
	if n.Load() != 3 || !bytes.Equal(<-calls, original) {
		t.Fatal("нарушен бюджет или изменились байты")
	}
}
