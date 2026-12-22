package operator

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func testKey() []byte {
	key := make([]byte, 32)
	rand.Read(key)
	return key
}

func checkRequest(t *testing.T, r *http.Request, key []byte) []byte {
	t.Helper()
	b, err := io.ReadAll(r.Body)
	stamp := r.Header.Get("X-Mock-Timestamp")
	unix, parseErr := strconv.ParseInt(stamp, 10, 64)
	now := time.Now().Unix()
	if err != nil || r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || parseErr != nil || unix < now-2 || unix > now || stamp != strconv.FormatInt(unix, 10) || len(r.Header.Values("X-Mock-Timestamp")) != 1 {
		t.Error("неверный запрос или время доставки")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(append([]byte(stamp+"."), b...))
	if len(r.Header.Values("X-Mock-Signature")) != 1 || r.Header.Get("X-Mock-Signature") != "v1="+hex.EncodeToString(mac.Sum(nil)) {
		t.Error("подпись не соответствует исходным байтам")
	}
	return b
}

func TestBackoff(t *testing.T) {
	for i, base := range []time.Duration{200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, time.Second} {
		for range 100 {
			pause := backoff(i + 1)
			if pause < base || pause > min(time.Second, base+base/10) {
				t.Fatal(pause)
			}
		}
	}
	if retryAfter("-1") != 0 || retryAfter("+5") != 0 || retryAfter("1.2") != 0 || retryAfter("3") != 3*time.Second || retryAfter("9999999999999999999999") < time.Hour {
		t.Fatal("неверная пауза Retry-After")
	}
}

func TestSend(t *testing.T) {
	key := testKey()
	ev := event{"id", []byte("{ \"value\": 1 }\n")}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !bytes.Equal(checkRequest(t, r, key), ev.body) {
			t.Error("байты при отправке изменились")
		}
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Location", "/redirect")
			w.WriteHeader(307)
		case 2:
			w.WriteHeader(202)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case 3:
			panic(http.ErrAbortHandler)
		default:
			t.Error("лишняя попытка")
		}
	}))
	defer server.Close()
	o := New(nil, server.URL, key)
	for i, tc := range []struct {
		status int
		code   string
		retry  bool
	}{{307, "http_307", false}, {202, "timeout", true}, {0, "network_error", true}} {
		start := time.Now()
		res, err := o.send(t.Context(), ev)
		if err != nil || res.EventID != ev.id || res.Error == nil || *res.Error != tc.code || res.temporary != tc.retry || int(calls.Load()) != i+1 {
			t.Fatalf("исход %d: %v, %v", i, res, err)
		}
		if (res.HTTPStatus == nil) != (tc.status == 0) || res.HTTPStatus != nil && *res.HTTPStatus != tc.status {
			t.Error("статус ответа")
		}
		if i == 1 && (time.Since(start) < 950*time.Millisecond || time.Since(start) > 2*time.Second) {
			t.Error("таймаут получения тела")
		}
	}
}

func TestExplicitRetry(t *testing.T) {
	db := testDB(t)
	key := testKey()
	type call struct {
		stamp, sig string
		body       []byte
	}
	calls := make(chan call, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- call{r.Header.Get("X-Mock-Timestamp"), r.Header.Get("X-Mock-Signature"), checkRequest(t, r, key)}
		switch len(calls) {
		case 1:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(503)
		case 2:
			w.WriteHeader(429)
		case 3:
			w.WriteHeader(409)
		default:
			panic(http.ErrAbortHandler)
		}
	}))
	defer server.Close()
	o := New(db, server.URL, key)
	s := status(t, o, create(t, o, 5), "succeeded", "drop", true)
	start := time.Now()
	res, err := o.Deliver(t.Context(), s.EventID, false, true)
	if err != nil || res.HTTPStatus == nil || *res.HTTPStatus != 409 || res.Error == nil || *res.Error != "http_409" || len(calls) != 3 || time.Since(start) < 1400*time.Millisecond {
		t.Fatal("неверный итог повторов", err, res)
	}
	res, err = o.Deliver(t.Context(), s.EventID, false, false)
	if err != nil || res.HTTPStatus != nil || res.Error == nil || *res.Error != "network_error" || len(calls) != 4 {
		t.Fatal("обрыв соединения", err, res)
	}
	a, b := <-calls, <-calls
	if a.stamp == b.stamp || a.sig == b.sig || !bytes.Equal(a.body, b.body) {
		t.Fatal("время, подпись или байты при повторе")
	}
	awaitState(t, db, s.EventID, "dropped", 0, "drop")
}

func TestFailedDeliveries(t *testing.T) {
	db := testDB(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(503)
	}))
	defer server.Close()
	o := New(db, server.URL, testKey())
	stop := startWorker(t, o)
	for i, tc := range []struct {
		retry  bool
		tries  int
		reason string
	}{{false, 1, "http_503"}, {true, 1, "http_401"}, {true, 3, "http_503"}} {
		p := create(t, o, 10+i)
		s := status(t, o, p, "failed", "send", tc.retry)
		awaitState(t, db, s.EventID, "dropped", tc.tries, tc.reason)
		if status(t, o, p, "failed", "send", true) != s {
			t.Error("повтор изменил событие")
		}
	}
	stop()
	if calls.Load() != 5 {
		t.Fatal("число доставок", calls.Load())
	}
}
