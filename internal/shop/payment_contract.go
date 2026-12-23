package shop

import (
	"context"
	"errors"
)

var ErrOrderNotFound = errors.New("order_not_found")

type PaymentResult struct {
	AttemptID   string
	OrderID     string
	Outcome     string
	AmountCents int64
	MovementID  string
}

type OrderPayments interface {
	PayOrder(ctx context.Context, ownerID, orderID, key string) (PaymentResult, error)
}
