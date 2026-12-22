package mockclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"maddevs.test/payments/internal/mockapi"
	"maddevs.test/payments/internal/operator"
)

const topupID = "11111111-1111-4111-8111-111111111111"
const ownerID = "22222222-2222-4222-8222-222222222222"
const absentID = "33333333-3333-4333-8333-333333333333"
const omittedID = "44444444-4444-4444-8444-444444444444"

type fakeOperator struct {
	operator.Service
	create func(operator.CreateRequest) (operator.Payment, bool, error)
	lookup func([]string) (operator.LookupResult, error)
}

func (f fakeOperator) Create(_ context.Context, args operator.CreateRequest) (operator.Payment, bool, error) {
	return f.create(args)
}

func (f fakeOperator) Lookup(_ context.Context, ids []string) (operator.LookupResult, error) {
	return f.lookup(ids)
}

func TestClientAgainstMockRoutes(t *testing.T) {
	ids := []string{absentID, topupID, omittedID}
	args := operator.CreateRequest{TopupID: topupID, OwnerID: ownerID, AmountCents: "1230", Currency: "USD"}
	payment := operator.Payment{
		PaymentID: "55555555-5555-4555-8555-555555555555",
		TopupID:   topupID, OwnerID: ownerID, AmountCents: "1230", Currency: "USD",
		Status: "pending", UpdatedAt: time.Unix(1000, 0).UTC(),
	}
	var calls atomic.Int32
	mux := http.NewServeMux()
	mockapi.Register(mux, fakeOperator{
		create: func(got operator.CreateRequest) (operator.Payment, bool, error) {
			if got != args {
				t.Errorf("unexpected create request %+v", got)
			}
			return payment, calls.Add(1) == 1, nil
		},
		lookup: func(got []string) (operator.LookupResult, error) {
			if !reflect.DeepEqual(got, ids) {
				t.Errorf("lookup IDs = %v, want %v", got, ids)
			}
			return operator.LookupResult{Payments: []operator.Payment{payment}, Absent: []string{absentID}}, nil
		},
	}, "fake-service", "fake-control")
	server := httptest.NewServer(mux)
	defer server.Close()
	client := newClient(server.URL, "fake-service")

	for range 2 {
		got, err := client.Create(t.Context(), args)
		if err != nil || got != payment {
			t.Fatalf("create returned %+v, %v", got, err)
		}
	}
	got, err := client.Lookup(t.Context(), ids)
	if err != nil || !reflect.DeepEqual(got.Payments, []operator.Payment{payment}) ||
		!reflect.DeepEqual(got.Absent, []string{absentID}) || calls.Load() != 2 {
		t.Fatalf("lookup returned %+v, %v (create calls: %d)", got, err, calls.Load())
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var followed atomic.Bool
	redirect := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		followed.Store(true)
	}))
	defer redirect.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirect.URL, http.StatusFound)
	}))
	defer server.Close()
	client := newClient(server.URL, "fake-service")
	_, err := client.Create(t.Context(), operator.CreateRequest{TopupID: topupID})
	var response *HTTPError
	if !errors.As(err, &response) || response.StatusCode != 302 || followed.Load() {
		t.Fatalf("redirect followed=%t, err=%v", followed.Load(), err)
	}
}

func TestNoRetryAfterDroppedResponse(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) > 1 {
			if r.Header.Get("Idempotency-Key") != topupID {
				t.Error("missing idempotency key")
			}
			panic(http.ErrAbortHandler)
		}
		io.WriteString(w, `{"payments":[],"absent":[]}`)
	}))
	defer server.Close()
	client := newClient(server.URL, "fake-service")
	if _, err := client.Lookup(t.Context(), []string{topupID}); err != nil {
		t.Fatal(err)
	}
	_, err := client.Create(t.Context(), operator.CreateRequest{TopupID: topupID})
	if err == nil || requests.Load() != 2 {
		t.Fatalf("calls=%d, err=%v", requests.Load(), err)
	}
}

func TestTimeoutIncludesResponseBody(t *testing.T) {
	unblock := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-unblock
	}))
	defer server.Close()
	defer close(unblock)
	client := newClient(server.URL, "fake-service")
	started := time.Now()
	_, err := client.Lookup(t.Context(), []string{topupID})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > requestTimeout+2*time.Second {
		t.Fatalf("body read took %s, err=%v", time.Since(started), err)
	}
}

func TestHTTPErrorAndBackoff(t *testing.T) {
	for _, tc := range []struct {
		status int
		header string
		want   int64
	}{
		{409, "", -1}, {429, "3600", 3600}, {503, "0", 0}, {503, "-1", -1}, {503, "9223372036854775808", -1},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.header != "" {
				w.Header().Set("Retry-After", tc.header)
			}
			w.WriteHeader(tc.status)
			io.WriteString(w, "confidential upstream body")
		}))
		_, err := newClient(server.URL, "fake-service").Lookup(t.Context(), []string{topupID})
		server.Close()
		var response *HTTPError
		if !errors.As(err, &response) || response.StatusCode != tc.status || strings.Contains(err.Error(), "confidential") {
			t.Fatalf("HTTP %d: unexpected error %v", tc.status, err)
		}
		if tc.want == -1 && response.RetryAfterSeconds != nil ||
			tc.want != -1 && (response.RetryAfterSeconds == nil || *response.RetryAfterSeconds != tc.want) {
			t.Fatalf("bad Retry-After for %q: %+v", tc.header, response)
		}
	}
}

func TestMalformedAndAmbiguousLookupResponses(t *testing.T) {
	for _, body := range []string{
		`{}`, `{"payments":[]}`, `{"payments":[],"absent":null}`,
		`{"payments":[],"absent":[]}{}`, `{"payments":[],"absent":[]}` + strings.Repeat(" ", maxResponseBytes),
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, body)
		}))
		_, err := newClient(server.URL, "fake-service").Lookup(t.Context(), []string{topupID})
		server.Close()
		if err == nil {
			t.Fatal("invalid lookup response accepted")
		}
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result := operator.LookupResult{
			Payments: []operator.Payment{{TopupID: topupID}, {TopupID: absentID}},
			Absent:   []string{topupID, topupID},
		}
		json.NewEncoder(w).Encode(result)
	}))
	defer server.Close()
	result, err := newClient(server.URL, "fake-service").Lookup(t.Context(), []string{topupID})
	if err != nil || len(result.Payments) != 2 || !reflect.DeepEqual(result.Absent, []string{topupID, topupID}) {
		t.Fatalf("lost diagnostic data: %+v %v", result, err)
	}
}
