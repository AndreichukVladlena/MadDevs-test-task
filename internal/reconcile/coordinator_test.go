package reconcile_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"maddevs.test/payments/internal/operator"
	"maddevs.test/payments/internal/reconcile"
	"maddevs.test/payments/internal/shop"
)

func TestManualRegistrationWaitsForRecoveryAndOutlivesRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(t, 1)
		recovering, recoverNow := make(chan struct{}), make(chan struct{})
		looking, reply := make(chan struct{}), make(chan struct{})
		var registrations int
		store := fakeStore{
			recover: func(ctx context.Context) error {
				close(recovering)
				select {
				case <-recoverNow:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			begin: func(_ context.Context, kind string) (string, shop.RunSession, error) {
				registrations++
				if kind != "manual" {
					t.Errorf("registration kind %s", kind)
				}
				return "run-1", s, nil
			},
		}
		gateway := fakeGateway{lookup: func(ctx context.Context, ids []string) (operator.LookupResult, error) {
			close(looking)
			select {
			case <-reply:
				return payments(ids), nil
			case <-ctx.Done():
				return operator.LookupResult{}, ctx.Err()
			}
		}}
		c := reconcile.New(store, gateway, reconcile.Config{DisableAutomatic: true, Interval: 10 * time.Millisecond})
		defer launch(t, c)()
		<-recovering
		registration, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		if _, _, err := c.Trigger(registration); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Trigger during recovery returned %v", err)
		}
		if registrations != 0 {
			t.Fatalf("registered during recovery: %d", registrations)
		}
		close(recoverNow)
		request, endRequest := context.WithCancel(t.Context())
		trigger(t, c, request, "run-1", false)
		endRequest()
		<-looking

		var joined sync.WaitGroup
		for range 20 {
			joined.Go(func() {
				if id, joined, err := c.Trigger(t.Context()); id != "run-1" || !joined || err != nil {
					t.Errorf("concurrent Trigger = (%s, %v, %v)", id, joined, err)
				}
			})
		}
		joined.Wait()
		close(reply)
		<-s.closed
		time.Sleep(50 * time.Millisecond)
		if registrations != 1 || s.finishCalls != 1 || s.reason != "" || s.records["1"].Payment == nil {
			t.Fatalf("registrations=%d finish=(%d, %q) records=%v", registrations, s.finishCalls, s.reason, s.records)
		}
	})
}

func TestStartupAndTimerJoinWithoutQueuingTicks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 100 * time.Millisecond
		first, second := newSession(t, 1), newSession(t, 0)
		var registrations []string
		release := make(chan struct{})
		store := fakeStore{begin: func(_ context.Context, kind string) (string, shop.RunSession, error) {
			registrations = append(registrations, kind)
			switch len(registrations) {
			case 1:
				return "startup", first, nil
			case 2:
				return "timer", second, nil
			default:
				return "", nil, fmt.Errorf("unexpected registration %s", kind)
			}
		}}
		gateway := fakeGateway{lookup: func(ctx context.Context, ids []string) (operator.LookupResult, error) {
			select {
			case <-release:
				return payments(ids), nil
			case <-ctx.Done():
				return operator.LookupResult{}, ctx.Err()
			}
		}}
		c := reconcile.New(store, gateway, reconcile.Config{Interval: interval})
		defer launch(t, c)()
		trigger(t, c, t.Context(), "startup", true)
		time.Sleep(5*interval + interval/2)
		trigger(t, c, t.Context(), "startup", true)
		close(release)
		<-first.closed
		time.Sleep(interval / 4)
		synctest.Wait()
		if !slices.Equal(registrations, []string{"startup"}) {
			t.Fatalf("queued ticks: %v", registrations)
		}
		<-second.closed
		if !slices.Equal(registrations, []string{"startup", "timer"}) {
			t.Fatalf("registrations = %v", registrations)
		}
	})
}

func TestStoreJoinAndRegistrationCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var registrations atomic.Int32
		store := fakeStore{begin: func(ctx context.Context, _ string) (string, shop.RunSession, error) {
			if registrations.Add(1) == 1 {
				<-ctx.Done()
				return "", nil, ctx.Err()
			}
			return "owned-elsewhere", nil, nil
		}}
		c := reconcile.New(store, fakeGateway{}, reconcile.Config{DisableAutomatic: true})
		defer launch(t, c)()
		request, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		if _, _, err := c.Trigger(request); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("registration error = %v", err)
		}
		trigger(t, c, t.Context(), "owned-elsewhere", true)
	})
}

func TestShutdownCancelsCallAndClosesSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(t, 2)
		started, canceled := make(chan struct{}), make(chan struct{})
		gateway := fakeGateway{lookup: func(ctx context.Context, _ []string) (operator.LookupResult, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return operator.LookupResult{}, ctx.Err()
		}}
		c := reconcile.New(beginOnly(s), gateway, reconcile.Config{DisableAutomatic: true})
		stop := launch(t, c)
		trigger(t, c, t.Context(), "run-1", false)
		<-started
		stop()
		<-canceled
		<-s.closed
		if s.reason != "shutdown" || s.finishCalls != 1 || len(s.records) != 0 {
			t.Fatalf("finish=(%d, %q) records=%v", s.finishCalls, s.reason, s.records)
		}
		if _, _, err := c.Trigger(t.Context()); !errors.Is(err, context.Canceled) {
			t.Fatalf("Trigger after shutdown returned %v", err)
		}
	})
}

// A final report is already visible while the session is releasing its lock.
type closingSession struct {
	*fakeSession
	closing chan struct{}
}

func (s closingSession) Close() error {
	close(s.closing)
	time.Sleep(time.Millisecond)
	return s.fakeSession.Close()
}

func TestTriggerAfterFinalReportStartsNewRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := closingSession{newSession(t, 0), make(chan struct{})}
		second := newSession(t, 0)
		var calls int
		store := fakeStore{begin: func(context.Context, string) (string, shop.RunSession, error) {
			calls++
			if calls == 1 {
				return "first", first, nil
			}
			return "second", second, nil
		}}
		c := reconcile.New(store, fakeGateway{}, reconcile.Config{DisableAutomatic: true})
		defer launch(t, c)()
		trigger(t, c, t.Context(), "first", false)
		<-first.closing
		trigger(t, c, t.Context(), "second", false)
		<-second.closed
	})
}

type slowSession struct{ *fakeSession }

func (s slowSession) Record(ctx context.Context, id string, result shop.RunResult) error {
	time.Sleep(20 * time.Millisecond)
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.fakeSession.Record(ctx, id, result)
}

func TestBudgetDuringFirstCommitLeavesOtherPositionsTodo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := slowSession{newSession(t, 2)}
		store := fakeStore{begin: func(context.Context, string) (string, shop.RunSession, error) { return "run", s, nil }}
		gateway := fakeGateway{lookup: func(_ context.Context, ids []string) (operator.LookupResult, error) { return payments(ids), nil }}
		c := reconcile.New(store, gateway, reconcile.Config{DisableAutomatic: true, CycleTimeout: 10 * time.Millisecond})
		defer launch(t, c)()
		trigger(t, c, t.Context(), "run", false)
		<-s.closed
		if s.finishCalls != 1 || s.reason != "cycle_timeout" || len(s.records) != 1 || s.records["1"].Payment == nil {
			t.Fatalf("finish=%d reason=%q committed=%v", s.finishCalls, s.reason, s.records)
		}
	})
}
