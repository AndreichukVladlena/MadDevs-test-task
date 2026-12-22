package shop

import (
	"context"
	"time"

	"maddevs.test/payments/internal/operator"
)

type ReconcileStore interface {
	RecoverRuns(ctx context.Context) error
	BeginRun(ctx context.Context, trigger string) (runID string, session RunSession, err error)
}

type RunSession interface {
	Next(ctx context.Context, after int64, limit int) ([]RunItem, error)
	RetryUntil(ctx context.Context) (time.Time, error)
	DeferUntil(ctx context.Context, until time.Time) error
	PrepareResume(ctx context.Context, topupID string) (*operator.CreateRequest, error)
	Record(ctx context.Context, topupID string, result RunResult) error
	Unexpected(ctx context.Context, ref string, paymentID string) error
	Finish(ctx context.Context, reason string) error
	Close() error
}

type RunItem struct {
	Position int64
	TopupID  string
}

type RunResult struct {
	Payment *operator.Payment
	Problem string
}
