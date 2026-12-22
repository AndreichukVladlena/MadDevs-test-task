// Package mockclient implements the shop's HTTP connection to the mock operator.
package mockclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"maddevs.test/payments/internal/operator"
)

const mockURL = "http://mock:8080"
const requestTimeout = time.Second
const maxResponseBytes = 64 << 10

type Client struct {
	baseURL      string
	serviceToken string
	http         *http.Client
}

// HTTPError carries the operator's status and optional backoff for the caller.
type HTTPError struct {
	StatusCode        int
	RetryAfterSeconds *int64
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("mock: HTTP %d", e.StatusCode)
}

func (e *HTTPError) Retryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500 && e.StatusCode < 600
}

func (e *HTTPError) RetryAfter() time.Duration {
	if e.RetryAfterSeconds == nil || *e.RetryAfterSeconds <= 0 {
		return 0
	}
	// Не допустить переполнения при переводе секунд в наносекунды.
	const maxSeconds = int64((1<<63 - 1) / time.Second)
	return time.Duration(min(*e.RetryAfterSeconds, maxSeconds)) * time.Second
}

// New creates a gateway restricted to the mock service on the Compose network.
func New(serviceToken string) *Client {
	return newClient(mockURL, serviceToken)
}

func newClient(baseURL, serviceToken string) *Client {
	dialer := &net.Dialer{Timeout: requestTimeout}
	return &Client{
		baseURL:      baseURL,
		serviceToken: serviceToken,
		http: &http.Client{
			Timeout: requestTimeout,
			Transport: &http.Transport{
				DialContext:            dialer.DialContext,
				DisableKeepAlives:      true,
				DisableCompression:     true,
				ResponseHeaderTimeout:  requestTimeout,
				MaxResponseHeaderBytes: 16 << 10,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (c *Client) Create(ctx context.Context, args operator.CreateRequest) (operator.Payment, error) {
	var payment operator.Payment
	err := c.post(ctx, "/payments", args.TopupID, args, &payment, http.StatusOK, http.StatusCreated)
	if err != nil {
		return operator.Payment{}, err
	}
	if payment.PaymentID == "" || payment.TopupID == "" || payment.OwnerID == "" ||
		payment.AmountCents == "" || payment.Currency == "" || payment.Status == "" || payment.UpdatedAt.IsZero() {
		return operator.Payment{}, errors.New("mock: incomplete create response")
	}
	return payment, nil
}

func (c *Client) Lookup(ctx context.Context, topupIDs []string) (operator.LookupResult, error) {
	var result operator.LookupResult
	args := struct {
		TopupIDs []string `json:"topup_ids"`
	}{topupIDs}
	if err := c.post(ctx, "/payments/lookup", "", args, &result, http.StatusOK); err != nil {
		return operator.LookupResult{}, err
	}
	if result.Payments == nil || result.Absent == nil {
		return operator.LookupResult{}, errors.New("mock: malformed lookup response")
	}
	// A missing requested ID remains missing. Only the operator can declare it absent.
	// Keep all returned entries so the caller can diagnose contradictory links.
	return result, nil
}

func (c *Client) post(ctx context.Context, path, key string, args, dst any, statuses ...int) error {
	payload, err := json.Marshal(args)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	// Disable request recreation in addition to using a new connection per call.
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Demo-Token", c.serviceToken)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	for _, status := range statuses {
		if resp.StatusCode == status {
			return readResponse(resp.Body, dst)
		}
	}
	failure := &HTTPError{StatusCode: resp.StatusCode}
	if retry := resp.Header.Values("Retry-After"); len(retry) == 1 {
		seconds, err := strconv.ParseUint(retry[0], 10, 63)
		if err == nil {
			value := int64(seconds)
			failure.RetryAfterSeconds = &value
		}
	}
	return failure
}

func readResponse(reader io.Reader, dst any) error {
	body, err := io.ReadAll(io.LimitReader(reader, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(body) > maxResponseBytes || json.Unmarshal(body, dst) != nil {
		return errors.New("mock: invalid JSON response")
	}
	return nil
}
