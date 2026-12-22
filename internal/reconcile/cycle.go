package reconcile

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"time"

	"maddevs.test/payments/internal/operator"
	"maddevs.test/payments/internal/shop"
)

const maxAttempts = 3

type batch struct {
	position int64
	ids      []string
	creates  []operator.CreateRequest
	attempt  int
	retryAt  time.Time
	busy     bool
}

type cycle struct {
	*Coordinator
	id      string
	session shop.RunSession

	cursor   int64
	end      bool
	batches  []*batch
	reason   string
	pause    time.Time
	inFlight int
	results  chan attemptResult
	active   activeCalls
}

func (c *Coordinator) runCycle(id string, session shop.RunSession) {
	ctx, cancel := context.WithTimeout(c.ctx, c.config.CycleTimeout)
	r := cycle{
		Coordinator: c, id: id, session: session,
		results: make(chan attemptResult, c.config.Parallelism),
	}
	slog.Info("reconcile run started", "run_id", id)
	err := r.execute(ctx)
	cancel()

	// Cancellation leaves unresolved positions in todo. Retain any operator
	// pause already received, even when it arrived at the end of the budget.
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), storageTimeout)
	defer stop()
	for r.inFlight > 0 {
		result := <-r.results
		r.inFlight--
		if err == nil {
			err = r.persistPause(cleanup, result)
		}
		r.logAttempt(result, time.Time{})
	}
	// Serialize publishing the final report and releasing its advisory lock
	// with new registrations. A finished run can no longer be joined.
	c.gate <- struct{}{}
	defer func() {
		if err := session.Close(); err != nil {
			slog.Error("reconcile close failed", "run_id", id, "error", err)
		}
		c.activeID = ""
		c.idleSince = time.Now()
		<-c.gate
	}()
	if err != nil {
		// In particular, a lost session cannot be replaced to write Finish.
		slog.Error("reconcile run interrupted", "run_id", id, "error", err, "max_in_flight", r.active.peak.Load())
		return
	}
	if err := session.Finish(cleanup, r.reason); err != nil {
		slog.Error("reconcile finish failed", "run_id", id, "error", err, "max_in_flight", r.active.peak.Load())
		return
	}
	slog.Info("reconcile run finished", "run_id", id, "reason", r.reason, "max_in_flight", r.active.peak.Load())
}

// execute owns every session operation. Only the gateway calls run in
// goroutines. The result channel has room for all calls even during cleanup.
func (r *cycle) execute(ctx context.Context) error {
	read, cancel := storageContext(ctx)
	until, err := r.session.RetryUntil(read)
	cancel()
	if err != nil {
		return err
	}
	r.pause = until

	for ctx.Err() == nil {
		// Process a completed response before issuing further work. In
		// particular, its Retry-After or final failure can stop dispatch.
		select {
		case result := <-r.results:
			if err := r.accept(ctx, result); err != nil {
				return err
			}
			continue
		default:
		}

		if r.reason != "" && r.inFlight == 0 || r.end && len(r.batches) == 0 {
			return nil
		}
		var wake time.Time
		if r.reason == "" && r.inFlight < r.config.Parallelism {
			now := time.Now()
			b, retryAt := r.readyBatch(now)
			if b == nil && !r.end && len(r.batches) < r.config.Parallelism {
				if err := r.loadBatch(ctx); err != nil {
					return err
				}
				continue
			}
			if b != nil || !retryAt.IsZero() {
				wake = latest(retryAt, latest(r.pause, r.calls.nextAt()))
				if b != nil && !wake.After(now) {
					if ctx.Err() == nil {
						r.dispatch(ctx, b)
					}
					continue
				}
			}
		}

		var timer *time.Timer
		var timerC <-chan time.Time
		if !wake.IsZero() {
			timer = time.NewTimer(time.Until(wake))
			timerC = timer.C
		}
		select {
		case <-ctx.Done():
		case <-timerC:
		case result := <-r.results:
			err = r.accept(ctx, result)
		}
		if timer != nil {
			timer.Stop()
		}
		if err != nil {
			return err
		}
	}

	if r.reason == "" {
		r.reason = "cycle_timeout"
		if r.ctx.Err() != nil {
			r.reason = "shutdown"
		} else if r.pause.After(time.Now()) {
			r.reason = "retry_after"
		}
	}
	return nil
}

func (r *cycle) readyBatch(now time.Time) (*batch, time.Time) {
	var nextRetry time.Time
	for _, b := range r.batches {
		if b.busy {
			continue
		}
		if len(b.creates) != 0 || !b.retryAt.After(now) {
			return b, time.Time{}
		}
		if nextRetry.IsZero() || b.retryAt.Before(nextRetry) {
			nextRetry = b.retryAt
		}
	}
	return nil, nextRetry
}

func (r *cycle) loadBatch(ctx context.Context) error {
	ctx, cancel := storageContext(ctx)
	defer cancel()
	items, err := r.session.Next(ctx, r.cursor, r.config.BatchSize)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		r.end = true
		return nil
	}
	b := &batch{position: items[0].Position, ids: make([]string, 0, len(items))}
	for _, item := range items {
		b.ids = append(b.ids, item.TopupID)
		r.cursor = item.Position
	}
	r.batches = append(r.batches, b)
	return nil
}

// Expiring the HTTP budget must not cancel an in-progress transaction
// and lose the connection that owns the session lock.
func storageContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), storageTimeout)
}

func retryDelay(attempt int) time.Duration {
	base := 200 * time.Millisecond << (attempt - 1)
	return base + rand.N(base/10+1)
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
