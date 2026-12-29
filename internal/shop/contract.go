package shop

import (
	"context"
	"errors"
	"time"

	"maddevs.test/payments/internal/operator"
)

var (
	ErrKeyConflict     = errors.New("key_conflict")
	ErrInvalidCurrency = errors.New("invalid_currency")
	ErrInvalidAmount   = errors.New("invalid_amount")
	ErrBalanceLimit    = errors.New("balance_limit_exceeded")
	ErrEventConflict   = errors.New("event_conflict")
)

type Gateway interface {
	Create(context.Context, operator.CreateRequest) (operator.Payment, error)
	Lookup(context.Context, []string) (operator.LookupResult, error)
}

type Delivery struct {
	EventID    string           `json:"event_id"`
	OccurredAt time.Time        `json:"occurred_at"`
	Payment    operator.Payment `json:"payment"`
}

type Commands interface {
	CreateOrder(ctx context.Context, ownerID, key, name string, cents int64) (Order, bool, error)
	CreateTopup(ctx context.Context, ownerID, key string, cents int64, currency string) (topupID string, status int, err error)
	Accept(ctx context.Context, event Delivery, signedAt, receivedAt time.Time, bodySHA256 [32]byte) (duplicate bool, err error)
}
