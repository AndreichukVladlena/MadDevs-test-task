package shopapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"maddevs.test/payments/internal/shop"
)

type timedBody struct {
	io.ReadCloser
	firstRead time.Time
}

func (b *timedBody) Read(p []byte) (int, error) {
	if b.firstRead.IsZero() {
		b.firstRead = time.Now()
	}
	return b.ReadCloser.Read(p)
}

type timedResponse struct {
	*httptest.ResponseRecorder
	written time.Time
}

func (w *timedResponse) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	w.written = time.Now()
	return n, err
}

func TestWebhookMeasurements(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	var processID string
	for _, tc := range []struct {
		name, reason string
		status       int
		duplicate    bool
		err          error
	}{
		{"accepted", "", 202, false, nil},
		{"duplicate", "", 200, true, nil},
		{"conflict", "event_conflict", 409, false, shop.ErrEventConflict},
		{"failure", "temporarily_unavailable", 503, false, errors.New("private details")},
		{"forged", "invalid_signature", 401, false, nil},
		{"partial", "invalid_event", 422, false, nil},
		{"stale", "stale_delivery", 401, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			mux := http.NewServeMux()
			accepted := false
			Register(mux, nil, testCommands{accept: func(context.Context, shop.Delivery, time.Time, time.Time, [32]byte) (bool, error) {
				accepted = true
				return tc.duplicate, tc.err
			}}, Config{WebhookSecret: secret})
			body := eventBody
			stamp := time.Now().Unix()
			if tc.name == "partial" {
				body = strings.Replace(body, "succeeded", "unknown", 1)
			}
			if tc.name == "stale" {
				stamp -= 600
			}
			req := signedWebhook(strconv.FormatInt(stamp, 10), body)
			if tc.name == "forged" {
				req.Header.Set("X-Mock-Signature", "v1="+strings.Repeat("0", 64))
			}
			req.Header.Set("X-Request-Id", "untrusted")
			req.Header.Set("X-Demo-Token", "private token")
			reader := &timedBody{ReadCloser: req.Body}
			req.Body = reader
			w := &timedResponse{ResponseRecorder: httptest.NewRecorder()}
			w.Header().Set("X-Request-Id", testKey)
			mux.ServeHTTP(w, req)

			_, raw, found := strings.Cut(logs.String(), "stage10 ")
			var m map[string]any
			if !found || json.Unmarshal([]byte(raw), &m) != nil || len(m) != 14 {
				t.Fatal("expected one delivery record with only safe fields")
			}
			if processID == "" {
				processID, _ = m["process_id"].(string)
			}
			if m["v"] != 1.0 || m["kind"] != "delivery" || processID == "" || m["process_id"] != processID ||
				m["request_id"] != testKey || w.Code != tc.status || m["http_status"] != float64(tc.status) ||
				m["duplicate"] != tc.duplicate || m["reason"] != tc.reason {
				t.Fatal("incorrect delivery metadata")
			}
			var want shop.Delivery
			if accepted {
				want, _ = decodeDelivery([]byte(eventBody))
			}
			if m["event_id"] != want.EventID || m["payment_id"] != want.Payment.PaymentID || m["topup_id"] != want.Payment.TopupID {
				t.Fatal("untrusted or missing identifiers")
			}
			start, err := time.Parse(time.RFC3339Nano, m["started_at"].(string))
			ack, ackErr := time.Parse(time.RFC3339Nano, m["ack_at"].(string))
			if err != nil || ackErr != nil || start.Location() != time.UTC || ack.Location() != time.UTC ||
				reader.firstRead.IsZero() || w.written.IsZero() || start.After(reader.firstRead) || ack.Before(w.written) ||
				m["started_ns"].(float64) < 0 || m["ack_ns"].(float64) < m["started_ns"].(float64) {
				t.Fatal("incorrect measurement boundaries")
			}
		})
	}
}
