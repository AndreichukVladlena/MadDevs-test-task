package reconcile_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"maddevs.test/payments/internal/operator"
	"maddevs.test/payments/internal/reconcile"
	"maddevs.test/payments/internal/shop"
)

type fakeStore struct {
	recover func(context.Context) error
	begin   func(context.Context, string) (string, shop.RunSession, error)
}

func (s fakeStore) RecoverRuns(ctx context.Context) error {
	if s.recover == nil {
		return nil
	}
	return s.recover(ctx)
}

func (s fakeStore) BeginRun(ctx context.Context, trigger string) (string, shop.RunSession, error) {
	return s.begin(ctx, trigger)
}

type fakeSession struct {
	t           *testing.T
	plan        []shop.RunItem
	after       []int64
	records     map[string]shop.RunResult
	prepared    []string
	unexpected  [][2]string
	retryUntil  time.Time
	finishCalls int
	reason      string
	closed      chan struct{}
	inMethod    atomic.Bool

	next    func(int64) error
	deferTo func(time.Time)
	prepare func(string) (*operator.CreateRequest, error)
	finish  func() error
}

func newSession(t *testing.T, size int) *fakeSession {
	s := &fakeSession{t: t, records: make(map[string]shop.RunResult), closed: make(chan struct{})}
	for i := 1; i <= size; i++ {
		s.plan = append(s.plan, shop.RunItem{Position: int64(i), TopupID: fmt.Sprint(i)})
	}
	return s
}

func (s *fakeSession) enter() func() {
	if !s.inMethod.CompareAndSwap(false, true) {
		s.t.Error("overlapping RunSession calls")
	}
	return func() { s.inMethod.Store(false) }
}

func (s *fakeSession) Next(_ context.Context, after int64, limit int) ([]shop.RunItem, error) {
	defer s.enter()()
	s.after = append(s.after, after)
	if s.next != nil {
		if err := s.next(after); err != nil {
			return nil, err
		}
	}
	return s.plan[after:min(after+int64(limit), int64(len(s.plan)))], nil
}

func (s *fakeSession) RetryUntil(context.Context) (time.Time, error) {
	defer s.enter()()
	return s.retryUntil, nil
}

func (s *fakeSession) DeferUntil(_ context.Context, until time.Time) error {
	defer s.enter()()
	if until.After(s.retryUntil) {
		s.retryUntil = until
	}
	if s.deferTo != nil {
		s.deferTo(until)
	}
	return nil
}

func (s *fakeSession) PrepareResume(_ context.Context, id string) (*operator.CreateRequest, error) {
	defer s.enter()()
	s.prepared = append(s.prepared, id)
	if s.prepare == nil {
		s.records[id] = shop.RunResult{Problem: "known_payment_absent"}
		return nil, nil
	}
	return s.prepare(id)
}

func (s *fakeSession) Record(_ context.Context, id string, result shop.RunResult) error {
	defer s.enter()()
	if _, ok := s.records[id]; ok {
		s.t.Errorf("duplicate result for %s", id)
	}
	s.records[id] = result
	return nil
}

func (s *fakeSession) Unexpected(_ context.Context, ref string, paymentID string) error {
	defer s.enter()()
	s.unexpected = append(s.unexpected, [2]string{ref, paymentID})
	return nil
}

func (s *fakeSession) Finish(_ context.Context, reason string) error {
	defer s.enter()()
	s.finishCalls++
	s.reason = reason
	if s.finish != nil {
		return s.finish()
	}
	return nil
}

func (s *fakeSession) Close() error {
	defer close(s.closed)
	defer s.enter()()
	return nil
}

type fakeGateway struct {
	lookup func(context.Context, []string) (operator.LookupResult, error)
	create func(context.Context, operator.CreateRequest) (operator.Payment, error)
}

func (g fakeGateway) Lookup(ctx context.Context, ids []string) (operator.LookupResult, error) {
	return g.lookup(ctx, ids)
}

func (g fakeGateway) Create(ctx context.Context, req operator.CreateRequest) (operator.Payment, error) {
	return g.create(ctx, req)
}

func payments(ids []string) operator.LookupResult {
	result := operator.LookupResult{}
	for _, id := range ids {
		result.Payments = append(result.Payments, operator.Payment{
			TopupID: id, PaymentID: "payment-" + id, Status: "succeeded", AmountCents: "1000",
		})
	}
	return result
}

func beginOnly(s *fakeSession) fakeStore {
	return fakeStore{begin: func(context.Context, string) (string, shop.RunSession, error) {
		return "run-1", s, nil
	}}
}

func launch(t *testing.T, c *reconcile.Coordinator) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	return func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

func trigger(t *testing.T, c *reconcile.Coordinator, ctx context.Context, wantID string, wantJoined bool) {
	t.Helper()
	if id, joined, err := c.Trigger(ctx); id != wantID || joined != wantJoined || err != nil {
		t.Fatalf("Trigger = (%q, %t, %v), want (%q, %t, nil)", id, joined, err, wantID, wantJoined)
	}
}
