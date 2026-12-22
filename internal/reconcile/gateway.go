package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"maddevs.test/payments/internal/mockclient"
	"maddevs.test/payments/internal/operator"
)

const requestTimeout = time.Second

type callWindow struct {
	starts [5]time.Time
	next   int
}

func (w *callWindow) nextAt() time.Time {
	return w.starts[w.next].Add(time.Second)
}

func (w *callWindow) add(start time.Time) {
	w.starts[w.next] = start
	w.next = (w.next + 1) % len(w.starts)
}

type activeCalls struct {
	count atomic.Int32
	peak  atomic.Int32
}

func (a *activeCalls) begin() {
	count := a.count.Add(1)
	for peak := a.peak.Load(); count > peak; peak = a.peak.Load() {
		if a.peak.CompareAndSwap(peak, count) {
			break
		}
	}
}

type attemptResult struct {
	batch    *batch
	number   int
	started  time.Time
	finished time.Time

	createID   string
	payment    operator.Payment
	lookup     operator.LookupResult
	err        error
	status     int
	retryAt    time.Time
	rejected   bool
	incomplete bool
}

func (r *cycle) dispatch(ctx context.Context, b *batch) {
	b.busy = true
	r.inFlight++
	var create *operator.CreateRequest
	if len(b.creates) != 0 {
		request := b.creates[0]
		b.creates = b.creates[1:]
		create = &request
	} else {
		b.attempt++
	}
	result := attemptResult{batch: b, number: b.attempt}
	ids := b.ids
	started := make(chan time.Time, 1)
	go func() {
		call, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		r.active.begin()
		result.started = time.Now()
		started <- result.started
		if create == nil {
			result.lookup, result.err = r.gateway.Lookup(call, ids)
		} else {
			result.createID = create.TopupID
			result.number = 1
			result.payment, result.err = r.gateway.Create(call, *create)
		}
		result.finished = time.Now()
		r.active.count.Add(-1)
		if result.err == nil {
			result.err = call.Err()
		}
		var response *mockclient.HTTPError
		if errors.As(result.err, &response) {
			result.status = response.StatusCode
			result.rejected = !response.Retryable()
			if delay := response.RetryAfter(); delay > 0 {
				result.retryAt = result.finished.Add(delay)
			}
		} else if result.err == nil && create == nil {
			result.status = http.StatusOK
		}
		r.results <- result
	}()
	r.calls.add(<-started)
}

func (r *cycle) persistPause(ctx context.Context, result attemptResult) error {
	if result.retryAt.IsZero() {
		return nil
	}
	r.pause = latest(r.pause, result.retryAt)
	return r.session.DeferUntil(ctx, result.retryAt)
}

func (r *cycle) logAttempt(result attemptResult, retryAt time.Time) {
	operation := "lookup"
	if result.createID != "" {
		operation = "create"
	}
	reason := "ok"
	switch {
	case result.rejected:
		reason = "http_rejected"
	case errors.Is(result.err, context.DeadlineExceeded):
		reason = "request_timeout"
	case errors.Is(result.err, context.Canceled):
		reason = "canceled"
	case result.err != nil:
		reason = "request_failed"
	case result.incomplete:
		reason = "lookup_incomplete"
	}

	delay := time.Duration(0)
	if !retryAt.IsZero() {
		next := latest(retryAt, latest(r.pause, r.calls.nextAt()))
		delay = max(0, next.Sub(result.finished))
	}
	slog.Info("reconcile attempt",
		"run_id", r.id, "position", result.batch.position,
		"operation", operation, "attempt", result.number, "reason", reason,
		"http_status", result.status, "started_at", result.started.UTC(),
		"finished_at", result.finished.UTC(), "duration", result.finished.Sub(result.started),
		"retry_in", delay, "retry_after_at", result.retryAt.UTC(),
		"max_in_flight", r.active.peak.Load())
}
