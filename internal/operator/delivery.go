package operator

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"
)

const requestTimeout = time.Second

func attemptLimit(retry bool) int {
	if retry {
		return 3
	}
	return 1
}

func backoff(attempt int) time.Duration {
	base := min(time.Second, 200*time.Millisecond<<min(attempt-1, 3))
	return min(time.Second, base+rand.N(base/10+1))
}

func retryAfter(value string) time.Duration {
	if value == "" {
		return 0
	}
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return 0
		}
	}
	// При переполнении не превращаем длинный запрет в немедленный повтор.
	seconds, _ := strconv.ParseUint(value, 10, 64)
	return time.Duration(min(seconds, uint64((1<<63-1)/time.Second))) * time.Second
}

func (o *Operator) Deliver(ctx context.Context, id string, newEventID, retry bool) (DeliveryResult, error) {
	ev := event{id: id}
	err := o.db.QueryRowContext(ctx, "SELECT body FROM mock.mock_events WHERE event_id=$1", id).Scan(&ev.body)
	if errors.Is(err, sql.ErrNoRows) {
		return DeliveryResult{}, ErrNotFound
	}
	if err != nil {
		return DeliveryResult{}, err
	}
	if newEventID {
		var original snapshot
		if err := json.Unmarshal(ev.body, &original); err != nil {
			return DeliveryResult{}, err
		}
		ev, err = saveEvent(ctx, o.db, original, true, "hold", false)
		if err != nil {
			return DeliveryResult{}, err
		}
	}
	for i := 1; ; i++ {
		result, err := o.send(ctx, ev)
		if err != nil {
			return DeliveryResult{}, err
		}
		if !result.temporary || i == attemptLimit(retry) {
			return result.DeliveryResult, nil
		}
		// Ручная команда не сокращает Retry-After ради срока HTTP-ответа.
		delay := max(backoff(i), result.after)
		if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
			return result.DeliveryResult, nil
		}
		select {
		case <-ctx.Done():
			return result.DeliveryResult, nil
		case <-time.After(delay):
		}
	}
}

type outcome struct {
	DeliveryResult
	temporary bool
	after     time.Duration
}

func (o *Operator) send(ctx context.Context, ev event) (outcome, error) {
	if len(o.secret) != 32 {
		return outcome{}, errors.New("неверная длина ключа мока")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.webhookURL, bytes.NewReader(ev.body))
	if err != nil {
		return outcome{}, errors.New("неверный адрес вебхука")
	}
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, o.secret)
	mac.Write([]byte(stamp + "."))
	mac.Write(ev.body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Mock-Timestamp", stamp)
	req.Header.Set("X-Mock-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))

	result := outcome{DeliveryResult: DeliveryResult{EventID: ev.id}}
	resp, err := o.client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		result.HTTPStatus = &resp.StatusCode
		result.after = retryAfter(resp.Header.Get("Retry-After"))
		_, err = io.Copy(io.Discard, resp.Body)
	}
	if result.HTTPStatus != nil && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		status := resp.StatusCode
		code := "http_" + strconv.Itoa(status)
		result.Error = &code
		result.temporary = status == 429 || status >= 500 && status < 600
	} else if err != nil {
		code := "network_error"
		if errors.Is(err, context.DeadlineExceeded) {
			code = "timeout"
		}
		result.Error = &code
		result.temporary = true
	}
	return result, nil
}
