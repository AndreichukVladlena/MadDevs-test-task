package reconcile_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"maddevs.test/payments/internal/mockclient"
	"maddevs.test/payments/internal/operator"
	"maddevs.test/payments/internal/reconcile"
	"maddevs.test/payments/internal/shop"
)

func TestAC18SequentialPartialResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(t, 5)
		var requests [][]string
		gateway := fakeGateway{lookup: func(_ context.Context, ids []string) (operator.LookupResult, error) {
			requests = append(requests, slices.Clone(ids))
			if ids[0] == "1" {
				return payments(ids), nil
			}
			if s.records["1"].Payment == nil || s.records["2"].Payment == nil {
				t.Error("second batch requested before first batch was recorded")
			}
			return operator.LookupResult{}, &mockclient.HTTPError{StatusCode: 503}
		}}
		c := reconcile.New(beginOnly(s), gateway, reconcile.Config{DisableAutomatic: true, BatchSize: 2, Parallelism: 1})
		defer launch(t, c)()
		trigger(t, c, t.Context(), "run-1", false)
		<-s.closed
		want := [][]string{{"1", "2"}, {"3", "4"}, {"3", "4"}, {"3", "4"}}
		if !slices.EqualFunc(requests, want, slices.Equal[[]string]) || !slices.Equal(s.after, []int64{0, 2}) {
			t.Fatalf("requests=%v cursors=%v", requests, s.after)
		}
		checkTotals(t, s, 2, 2, 1, 2000)
		if s.reason != "lookup_attempts_exhausted" || s.finishCalls != 1 {
			t.Fatalf("finish=(%d, %q)", s.finishCalls, s.reason)
		}
	})
}

func TestAC18InterruptedSessionRetainsCommittedResults(t *testing.T) {
	for _, afterLast := range []bool{false, true} {
		name := "after_first_batch"
		if afterLast {
			name = "during_finish"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newSession(t, 5)
				broken := errors.New("connection lost")
				if afterLast {
					s.finish = func() error { return broken }
				} else {
					s.next = func(after int64) error {
						if after == 2 {
							return broken
						}
						return nil
					}
				}
				gateway := fakeGateway{lookup: func(_ context.Context, ids []string) (operator.LookupResult, error) {
					return payments(ids), nil
				}}
				c := reconcile.New(beginOnly(s), gateway, reconcile.Config{DisableAutomatic: true, BatchSize: 2, Parallelism: 1})
				defer launch(t, c)()
				trigger(t, c, t.Context(), "run-1", false)
				<-s.closed
				if afterLast {
					checkTotals(t, s, 5, 0, 0, 5000)
					if s.finishCalls != 1 {
						t.Fatalf("Finish calls = %d, want one attempt", s.finishCalls)
					}
				} else {
					checkTotals(t, s, 2, 0, 3, 2000)
					if s.finishCalls != 0 {
						t.Fatalf("Finish called on broken session")
					}
				}
			})
		})
	}
}

func checkTotals(t *testing.T, s *fakeSession, checked, problematic, unprocessed, recoveredCents int) {
	t.Helper()
	payments, problems, cents := 0, 0, 0
	for _, result := range s.records {
		if result.Payment != nil && result.Problem == "" {
			payments++
			if result.Payment.Status == "succeeded" && result.Payment.AmountCents == "1000" {
				cents += 1000
			}
		}
		if result.Problem != "" && result.Payment == nil {
			problems++
		}
	}
	todo := len(s.plan) - len(s.records)
	if payments != checked || problems != problematic || todo != unprocessed || cents != recoveredCents {
		t.Fatalf("checked/problematic/unprocessed/cents = %d/%d/%d/%d, want %d/%d/%d/%d",
			payments, problems, todo, cents, checked, problematic, unprocessed, recoveredCents)
	}
}

func TestExhaustionDrainsOtherInFlightBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(t, 5)
		var mu sync.Mutex
		var calls []string
		gateway := fakeGateway{lookup: func(ctx context.Context, ids []string) (operator.LookupResult, error) {
			mu.Lock()
			calls = append(calls, ids[0])
			mu.Unlock()
			if ids[0] == "3" {
				time.Sleep(800 * time.Millisecond)
				return payments(ids), ctx.Err()
			}
			return operator.LookupResult{}, &mockclient.HTTPError{StatusCode: 503}
		}}
		c := reconcile.New(beginOnly(s), gateway, reconcile.Config{DisableAutomatic: true, BatchSize: 2})
		defer launch(t, c)()
		trigger(t, c, t.Context(), "run-1", false)
		<-s.closed
		slices.Sort(calls)
		if !slices.Equal(calls, []string{"1", "1", "1", "3"}) {
			t.Fatalf("lookup starts = %v", calls)
		}
		checkTotals(t, s, 2, 2, 1, 2000)
	})
}

func TestPartialLookupMatchesByReferenceAndRetriesOnlyMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(t, 6)
		resume := operator.CreateRequest{TopupID: "2", OwnerID: "owner", Currency: "USD", AmountCents: "1000"}
		s.prepare = func(id string) (*operator.CreateRequest, error) {
			if id == "2" {
				return &resume, nil
			}
			s.records[id] = shop.RunResult{Problem: "known_payment_absent"}
			return nil, nil
		}
		var lookups, creates int
		gateway := fakeGateway{
			lookup: func(_ context.Context, ids []string) (operator.LookupResult, error) {
				lookups++
				if lookups == 1 {
					result := payments([]string{"4", "1", "3", "extra", "extra"})
					result.Payments[0].PaymentID = "cross-linked"
					result.Payments[3].PaymentID = "cross-linked"
					result.Payments[4].PaymentID = "cross-linked"
					result.Absent = []string{"other", "6", "3", "2"}
					return result, nil
				}
				if !slices.Equal(ids, []string{"5"}) || s.records["1"].Payment == nil {
					t.Errorf("retry ids = %v, records = %v", ids, s.records)
				}
				return payments(ids), nil
			},
			create: func(_ context.Context, req operator.CreateRequest) (operator.Payment, error) {
				creates++
				if req != resume {
					t.Errorf("Create request = %+v, want %+v", req, resume)
				}
				return payments([]string{req.TopupID}).Payments[0], nil
			},
		}
		c := reconcile.New(beginOnly(s), gateway, reconcile.Config{DisableAutomatic: true})
		defer launch(t, c)()
		trigger(t, c, t.Context(), "run-1", false)
		<-s.closed
		if lookups != 2 || creates != 1 || !slices.Equal(s.prepared, []string{"2", "6"}) ||
			!slices.Equal(s.unexpected, [][2]string{{"extra", "cross-linked"}, {"other", ""}}) {
			t.Fatalf("lookups=%d creates=%d prepared=%v unexpected=%v", lookups, creates, s.prepared, s.unexpected)
		}
		if s.records["3"].Problem != "ambiguous_lookup" || s.records["4"].Problem != "ambiguous_lookup" {
			t.Fatalf("records = %v", s.records)
		}
		checkTotals(t, s, 3, 3, 0, 3000)
	})
}

func TestRetryAfterPersistsForManualRunAndLeavesTodo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := newSession(t, 1), newSession(t, 1)
		var startTimes []time.Time
		var pausedAt time.Time
		first.deferTo = func(until time.Time) { pausedAt = until }
		store := fakeStore{begin: func(_ context.Context, _ string) (string, shop.RunSession, error) {
			if len(startTimes) == 0 {
				return "first", first, nil
			}
			second.retryUntil = pausedAt
			return "second", second, nil
		}}
		gateway := fakeGateway{lookup: func(_ context.Context, ids []string) (operator.LookupResult, error) {
			startTimes = append(startTimes, time.Now())
			if len(startTimes) == 1 {
				seconds := int64(2)
				return operator.LookupResult{}, &mockclient.HTTPError{StatusCode: 429, RetryAfterSeconds: &seconds}
			}
			return payments(ids), nil
		}}
		c := reconcile.New(store, gateway, reconcile.Config{DisableAutomatic: true, CycleTimeout: 1500 * time.Millisecond})
		defer launch(t, c)()
		trigger(t, c, t.Context(), "first", false)
		synctest.Wait()
		if pausedAt.IsZero() {
			t.Fatal("Retry-After was not saved before waiting")
		}
		<-first.closed
		if first.reason != "retry_after" || len(first.records) != 0 {
			t.Fatalf("finish=%q records=%v", first.reason, first.records)
		}
		synctest.Wait()
		trigger(t, c, t.Context(), "second", false)
		<-second.closed
		if len(startTimes) != 2 || startTimes[1].Before(pausedAt) {
			t.Fatalf("lookup times=%v, Retry-After=%v", startTimes, pausedAt)
		}
	})
}

func TestCycleBudgetAndPerRequestTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(t, 2)
		var lengths []time.Duration
		gateway := fakeGateway{lookup: func(ctx context.Context, _ []string) (operator.LookupResult, error) {
			start := time.Now()
			<-ctx.Done()
			lengths = append(lengths, time.Since(start))
			return operator.LookupResult{}, ctx.Err()
		}}
		budget := 1500 * time.Millisecond
		c := reconcile.New(beginOnly(s), gateway, reconcile.Config{DisableAutomatic: true, CycleTimeout: budget})
		defer launch(t, c)()
		start := time.Now()
		trigger(t, c, t.Context(), "run-1", false)
		<-s.closed
		if len(lengths) != 2 || lengths[0] != time.Second || lengths[1] > 300*time.Millisecond ||
			time.Since(start) != budget || len(s.records) != 0 || s.reason != "cycle_timeout" {
			t.Fatalf("calls=%v cycle=%s records=%v reason=%s", lengths, time.Since(start), s.records, s.reason)
		}
	})
}

func TestSlidingWindowIncludesRetriesAndCreatesAcrossRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := newSession(t, 4), newSession(t, 1)
		first.prepare = func(id string) (*operator.CreateRequest, error) {
			return &operator.CreateRequest{TopupID: id}, nil
		}
		var starts []time.Time
		var lookups int
		store := fakeStore{begin: func(context.Context, string) (string, shop.RunSession, error) {
			if lookups == 0 {
				return "first", first, nil
			}
			return "second", second, nil
		}}
		gateway := fakeGateway{
			lookup: func(_ context.Context, ids []string) (operator.LookupResult, error) {
				starts = append(starts, time.Now())
				lookups++
				if lookups == 1 {
					return operator.LookupResult{}, &mockclient.HTTPError{StatusCode: 503}
				}
				if lookups == 2 {
					return operator.LookupResult{Absent: slices.Clone(ids)}, nil
				}
				return payments(ids), nil
			},
			create: func(_ context.Context, req operator.CreateRequest) (operator.Payment, error) {
				starts = append(starts, time.Now())
				return payments([]string{req.TopupID}).Payments[0], nil
			},
		}
		c := reconcile.New(store, gateway, reconcile.Config{DisableAutomatic: true})
		defer launch(t, c)()
		trigger(t, c, t.Context(), "first", false)
		<-first.closed
		synctest.Wait()
		trigger(t, c, t.Context(), "second", false)
		<-second.closed
		if len(starts) != 7 {
			t.Fatalf("call starts = %v", starts)
		}
		for i := 5; i < len(starts); i++ {
			if delta := starts[i].Sub(starts[i-5]); delta < time.Second {
				t.Fatalf("calls %d to %d spanned %s", i-5, i, delta)
			}
		}
		if delay := starts[1].Sub(starts[0]); delay < 200*time.Millisecond || delay > 220*time.Millisecond {
			t.Fatalf("retry delay = %s", delay)
		}
	})
}

func TestCreateFailureSavesPauseWithoutRepeatingCreate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(t, 1)
		s.prepare = func(id string) (*operator.CreateRequest, error) {
			return &operator.CreateRequest{TopupID: id}, nil
		}
		var lookups, creates int
		seconds := int64(4)
		gateway := fakeGateway{
			lookup: func(_ context.Context, ids []string) (operator.LookupResult, error) {
				lookups++
				return operator.LookupResult{Absent: slices.Clone(ids)}, nil
			},
			create: func(context.Context, operator.CreateRequest) (operator.Payment, error) {
				creates++
				return operator.Payment{}, &mockclient.HTTPError{StatusCode: 503, RetryAfterSeconds: &seconds}
			},
		}
		c := reconcile.New(beginOnly(s), gateway, reconcile.Config{DisableAutomatic: true})
		defer launch(t, c)()
		start := time.Now()
		trigger(t, c, t.Context(), "run-1", false)
		<-s.closed
		if lookups != 1 || creates != 1 || s.records["1"].Problem != "create_failed" ||
			!s.retryUntil.Equal(start.Add(4*time.Second)) {
			t.Fatalf("lookups=%d creates=%d records=%v pause=%v", lookups, creates, s.records, s.retryUntil)
		}
	})
}

func TestPermanentHTTPErrorDoesNotRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(t, 2)
		var calls int
		gateway := fakeGateway{lookup: func(context.Context, []string) (operator.LookupResult, error) {
			calls++
			return operator.LookupResult{}, &mockclient.HTTPError{StatusCode: 403}
		}}
		c := reconcile.New(beginOnly(s), gateway, reconcile.Config{DisableAutomatic: true, BatchSize: 1, Parallelism: 1})
		defer launch(t, c)()
		trigger(t, c, t.Context(), "run-1", false)
		<-s.closed
		if calls != 1 || len(s.records) != 1 || s.records["1"].Problem != "lookup_rejected" {
			t.Fatalf("calls=%d records=%v", calls, s.records)
		}
	})
}

func TestStaleAbsentRetriesOnlyNewlyBoundPayment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(t, 2)
		s.prepare = func(string) (*operator.CreateRequest, error) {
			return nil, shop.ErrStaleAbsent
		}
		var lookups [][]string
		gateway := fakeGateway{lookup: func(_ context.Context, ids []string) (operator.LookupResult, error) {
			lookups = append(lookups, slices.Clone(ids))
			if len(lookups) == 1 {
				found := payments([]string{"1"})
				found.Absent = []string{"2"}
				return found, nil
			}
			return payments(ids), nil
		}}
		c := reconcile.New(beginOnly(s), gateway, reconcile.Config{DisableAutomatic: true})
		defer launch(t, c)()
		trigger(t, c, t.Context(), "run-1", false)
		<-s.closed
		if !slices.EqualFunc(lookups, [][]string{{"1", "2"}, {"2"}}, slices.Equal[[]string]) {
			t.Fatalf("lookups=%v", lookups)
		}
		checkTotals(t, s, 2, 0, 0, 2000)
	})
}
