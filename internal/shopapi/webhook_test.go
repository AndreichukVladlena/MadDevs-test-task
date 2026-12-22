package shopapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"maddevs.test/payments/internal/shop"
)

var testNow = time.Date(2026, 12, 22, 12, 0, 0, 987654321, time.UTC)
var secret = bytes.Repeat([]byte{0xfc}, 32)

const eventID = "eccccccc-cccc-4ccc-8ccc-000000000001"
const eventBody = `{
  "event_id":"` + eventID + `","occurred_at":"2020-01-02T03:04:05Z",
  "payment":{"payment_id":"eccccccc-cccc-4ccc-8ccc-000000000002",
    "topup_id":"eccccccc-cccc-4ccc-8ccc-000000000003",
    "owner_id":"eccccccc-cccc-4ccc-8ccc-000000000004",
    "amount_cents":"10100","currency":"EUR","status":"succeeded","updated_at":"2020-01-02T03:04:05Z"}
}`

func signedWebhook(stamp, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/webhooks/mock", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Mock-Timestamp", stamp)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(stamp + "." + body))
	req.Header.Set("X-Mock-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
	return req
}

func webhookMux(cmd testCommands) *http.ServeMux {
	mux := http.NewServeMux()
	a := api{commands: cmd, config: Config{WebhookSecret: secret}, now: func() time.Time { return testNow }}
	a.register(mux)
	return mux
}

func TestWebhookFreshnessAndOriginalBytes(t *testing.T) {
	for _, offset := range []int64{-301, -300, 0, 300, 301} {
		t.Run(strconv.FormatInt(offset, 10), func(t *testing.T) {
			stamp := testNow.Unix() + offset
			calls := 0
			mux := webhookMux(testCommands{accept: func(_ context.Context, event shop.Delivery, signed, received time.Time, hash [32]byte) (bool, error) {
				calls++
				if event.EventID != eventID || event.OccurredAt.Year() != 2020 ||
					event.Payment.OwnerID != "eccccccc-cccc-4ccc-8ccc-000000000004" || event.Payment.TopupID == testTopup ||
					event.Payment.Currency != "EUR" || event.Payment.AmountCents != "10100" ||
					hash != sha256.Sum256([]byte(eventBody)) || signed.Unix() != stamp ||
					!received.Equal(testNow) {
					t.Fatalf("unexpected delivery or metadata: %+v %v %v", event, signed, received)
				}
				return false, nil
			}})
			req := signedWebhook(strconv.FormatInt(stamp, 10), eventBody)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if offset == -301 || offset == 301 {
				expectError(t, w, 401, "stale_delivery")
				if calls != 0 {
					t.Fatal("stale delivery reached commands")
				}
			} else if w.Code != 202 || calls != 1 || strings.TrimSpace(w.Body.String()) != `{"event_id":"`+eventID+`","duplicate":false}` {
				t.Fatalf("result %d: %s (%d calls)", w.Code, w.Body, calls)
			}
		})
	}
}

func TestInvalidWebhook(t *testing.T) {
	stamp := strconv.FormatInt(testNow.Unix(), 10)
	mux := webhookMux(testCommands{})

	for _, tc := range []struct {
		name, stamp, body string
		edit              func(*http.Request)
		status            int
		code              string
	}{
		{"missing signature", stamp, eventBody, func(r *http.Request) { r.Header.Del("X-Mock-Signature") }, 401, "invalid_signature"},
		{"duplicate signature", stamp, eventBody, func(r *http.Request) { r.Header.Add("X-Mock-Signature", r.Header.Get("X-Mock-Signature")) }, 401, "invalid_signature"},
		{"uppercase signature", stamp, eventBody, func(r *http.Request) {
			sig := r.Header.Get("X-Mock-Signature")
			r.Header.Set("X-Mock-Signature", "v1="+strings.ToUpper(sig[3:]))
		}, 401, "invalid_signature"},
		{"duplicate timestamp", stamp, eventBody, func(r *http.Request) { r.Header.Add("X-Mock-Timestamp", stamp) }, 401, "invalid_signature"},
		{"leading zero", "0" + stamp, eventBody, nil, 401, "invalid_signature"},
		{"timestamp overflow", "9223372036854775808", eventBody, nil, 401, "invalid_signature"},
		{"timestamp valid but far in future", "9223372036854775807", eventBody, nil, 401, "stale_delivery"},
		{"wrong MAC before stale", "10", eventBody, func(r *http.Request) {
			r.Header.Set("X-Mock-Signature", "v1="+strings.Repeat("0", 64))
		}, 401, "invalid_signature"},
		{"body changed without resigning", stamp, eventBody, func(r *http.Request) {
			r.Body = http.NoBody
		}, 401, "invalid_signature"},
		{"signed malformed JSON", stamp, "{", nil, 400, "invalid_request"},
		{"signed trailing JSON", stamp, eventBody + "{}", nil, 400, "invalid_request"},
		{"signed duplicate field", stamp, strings.Replace(eventBody, `"currency":`, `"currency":"USD","currency":`, 1), nil, 400, "invalid_request"},
		{"signed additional nested field", stamp, strings.Replace(eventBody, `"currency":`, `"extra":1,"currency":`, 1), nil, 400, "invalid_request"},
		{"signed empty event", stamp, "{}", nil, 422, "invalid_event"},
		{"signed null payment", stamp, `{"event_id":"` + eventID + `","occurred_at":"2020-01-02T03:04:05Z","payment":null}`, nil, 422, "invalid_event"},
		{"signed missing payment field", stamp, strings.Replace(eventBody, `"currency":"EUR",`, "", 1), nil, 422, "invalid_event"},
		{"signed wrong status", stamp, strings.Replace(eventBody, "succeeded", "credited", 1), nil, 422, "invalid_event"},
		{"signed wrong cents type", stamp, strings.Replace(eventBody, `"10100"`, `10100`, 1), nil, 422, "invalid_event"},
		{"signed wrong media type", stamp, eventBody, func(r *http.Request) {
			r.Header.Set("Content-Type", "text/plain")
		}, 415, "unsupported_media_type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := signedWebhook(tc.stamp, tc.body)
			if tc.edit != nil {
				tc.edit(req)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			expectError(t, w, tc.status, tc.code)
		})
	}
}

func TestWebhookRepeatedAndConcurrentDeliveries(t *testing.T) {
	var lock sync.Mutex
	var seen [32]byte
	calls := 0
	mux := webhookMux(testCommands{accept: func(_ context.Context, _ shop.Delivery, _, _ time.Time, hash [32]byte) (bool, error) {
		lock.Lock()
		defer lock.Unlock()
		calls++
		if calls == 1 {
			return false, fmt.Errorf("storage unavailable")
		}
		if calls == 2 {
			seen = hash
			return false, nil
		}
		if seen == hash {
			return true, nil
		}
		return false, fmt.Errorf("wrapped: %w", shop.ErrEventConflict)
	}})
	stamp := strconv.FormatInt(testNow.Unix(), 10)
	deliver := func(time, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, signedWebhook(time, body))
		return w
	}
	expectError(t, deliver(stamp, eventBody), 503, "temporarily_unavailable")
	const parallel = 16
	var group sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, parallel)
	for range parallel {
		group.Go(func() { results <- deliver(stamp, eventBody) })
	}
	group.Wait()
	close(results)
	newEvents := 0
	for w := range results {
		var reply struct {
			EventID   string `json:"event_id"`
			Duplicate bool   `json:"duplicate"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.EventID != eventID {
			t.Fatalf("unexpected response: %s", w.Body)
		}
		switch {
		case w.Code == 202 && !reply.Duplicate:
			newEvents++
		case w.Code == 200 && reply.Duplicate:
		default:
			t.Fatalf("unexpected HTTP %d: %s", w.Code, w.Body)
		}
	}
	if newEvents != 1 || calls != parallel+1 {
		t.Fatalf("accepted=%d, commands called=%d", newEvents, calls)
	}
	stale := strconv.FormatInt(testNow.Unix()-301, 10)
	expectError(t, deliver(stale, eventBody), 401, "stale_delivery")
	expectError(t, deliver(stamp, eventBody+" "), 409, "event_conflict")
	newStamp := strconv.FormatInt(testNow.Unix()+1, 10)
	if w := deliver(newStamp, eventBody); w.Code != 200 {
		t.Fatalf("resigned duplicate resulted in %d: %s", w.Code, w.Body)
	}
	if calls != parallel+3 || seen != sha256.Sum256([]byte(eventBody)) {
		t.Fatal("validated retries or original hash were lost")
	}
}
