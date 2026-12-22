// Package reconcile coordinates periodic and manual payment reconciliation.
package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"maddevs.test/payments/internal/shop"
)

const (
	defaultInterval = 30 * time.Second
	maxBatchSize    = 25
	maxParallelism  = 2
	defaultBudget   = 20 * time.Second
	storageTimeout  = 3 * time.Second
)

// Config uses the stand defaults for nonpositive durations and sizes.
// BatchSize and Parallelism are capped at 25 and 2, respectively.
type Config struct {
	DisableAutomatic bool
	Interval         time.Duration
	BatchSize        int
	Parallelism      int
	CycleTimeout     time.Duration
}

// Coordinator owns a single process lifetime and its reconciliation channel.
type Coordinator struct {
	store   shop.ReconcileStore
	gateway shop.Gateway
	config  Config

	started atomic.Bool
	ready   chan struct{}
	done    chan struct{}
	ctx     context.Context // published by closing ready

	// Registrations and active ID updates are serialized by gate. The owner
	// uses its session independently until it releases the database lock.
	gate      chan struct{}
	activeID  string
	idleSince time.Time
	cycles    sync.WaitGroup

	calls callWindow // consecutive cycles share the same sliding window
}

func New(store shop.ReconcileStore, gateway shop.Gateway, config Config) *Coordinator {
	if config.Interval <= 0 {
		config.Interval = defaultInterval
	}
	if config.BatchSize <= 0 {
		config.BatchSize = maxBatchSize
	}
	if config.Parallelism <= 0 {
		config.Parallelism = maxParallelism
	}
	if config.CycleTimeout <= 0 {
		config.CycleTimeout = defaultBudget
	}
	config.BatchSize = min(config.BatchSize, maxBatchSize)
	config.Parallelism = min(config.Parallelism, maxParallelism)
	return &Coordinator{
		store: store, gateway: gateway, config: config,
		ready: make(chan struct{}), done: make(chan struct{}), gate: make(chan struct{}, 1),
	}
}

// Run recovers interrupted runs before serving triggers. Its context owns all
// accepted cycles, and Run waits for the current session to close on shutdown.
func (c *Coordinator) Run(ctx context.Context) error {
	if !c.started.CompareAndSwap(false, true) {
		return errors.New("reconcile: Run already called")
	}
	defer close(c.done)
	for ctx.Err() == nil {
		recovery, cancel := context.WithTimeout(ctx, storageTimeout)
		err := c.store.RecoverRuns(recovery)
		cancel()
		if err == nil {
			break
		}
		slog.Warn("reconcile recovery failed", "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	if ctx.Err() != nil {
		return nil
	}

	c.ctx = ctx
	var ticks <-chan time.Time
	if !c.config.DisableAutomatic {
		ticker := time.NewTicker(c.config.Interval)
		defer ticker.Stop()
		ticks = ticker.C
		c.automatic("startup", time.Time{})
	}
	close(c.ready)

	for {
		select {
		case <-ctx.Done():
			// Wait out any registration. Since ctx is canceled, there can
			// be no Add from a subsequent registration after this barrier.
			c.gate <- struct{}{}
			<-c.gate
			c.cycles.Wait()
			return nil
		case tick := <-ticks:
			c.automatic("timer", tick)
		}
	}
}

// Trigger waits for recovery and registers (or joins) a manual cycle. Its
// context bounds only registration. The accepted cycle belongs to Run.
func (c *Coordinator) Trigger(ctx context.Context) (runID string, joined bool, err error) {
	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	case <-c.done:
		return "", false, context.Canceled
	case <-c.ready:
	}

	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	case <-c.ctx.Done():
		return "", false, c.ctx.Err()
	case c.gate <- struct{}{}:
	}
	defer func() { <-c.gate }()
	if err := c.ctx.Err(); err != nil {
		return "", false, err
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if c.activeID != "" {
		return c.activeID, true, nil
	}

	registration, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()
	return c.begin(registration, "manual")
}

func (c *Coordinator) automatic(trigger string, tick time.Time) {
	select {
	case c.gate <- struct{}{}:
	default:
		return
	}
	defer func() { <-c.gate }()
	if c.ctx.Err() != nil || c.activeID != "" || tick.Before(c.idleSince) {
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, storageTimeout)
	defer cancel()
	if _, _, err := c.begin(ctx, trigger); err != nil {
		slog.Warn("reconcile registration failed", "trigger", trigger, "error", err)
	}
}

// begin is called with gate held. The store also arbitrates registration
// when a session already exists outside this Coordinator.
func (c *Coordinator) begin(ctx context.Context, trigger string) (string, bool, error) {
	id, session, err := c.store.BeginRun(ctx, trigger)
	if err != nil || session == nil {
		return id, err == nil, err
	}
	c.activeID = id
	c.cycles.Go(func() {
		defer func() {
			c.gate <- struct{}{}
			c.activeID = ""
			c.idleSince = time.Now()
			<-c.gate
		}()
		defer func() {
			if err := session.Close(); err != nil {
				slog.Error("reconcile close failed", "run_id", id, "error", err)
			}
		}()
		c.runCycle(id, session)
	})
	return id, false, nil
}
