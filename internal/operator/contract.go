package operator

import (
	"context"
	"errors"
	"time"
)

var (
	ErrNotFound           = errors.New("not_found")
	ErrKeyConflict        = errors.New("key_conflict")
	ErrFinalStateConflict = errors.New("final_state_conflict")
	ErrInvalidTransition  = errors.New("invalid_transition")
)

type Payment struct {
	PaymentID   string    `json:"payment_id"`
	TopupID     string    `json:"topup_id"`
	OwnerID     string    `json:"owner_id"`
	AmountCents string    `json:"amount_cents"`
	Currency    string    `json:"currency"`
	Status      string    `json:"status"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type CreateRequest struct {
	TopupID     string `json:"topup_id"`
	OwnerID     string `json:"owner_id"`
	AmountCents string `json:"amount_cents"`
	Currency    string `json:"currency"`
}

type LookupResult struct {
	Payments []Payment `json:"payments"`
	Absent   []string  `json:"absent"`
}

type StatusResult struct {
	Payment Payment `json:"payment"`
	EventID string  `json:"event_id"`
}

type DeliveryResult struct {
	EventID    string  `json:"event_id"`
	HTTPStatus *int    `json:"http_status"`
	Error      *string `json:"error"`
}

type Service interface {
	Dashboard(ctx context.Context, page int, search string) ([]DashboardPayment, error)
	Create(ctx context.Context, req CreateRequest) (payment Payment, created bool, err error)
	Lookup(ctx context.Context, topupIDs []string) (LookupResult, error)
	SetStatus(ctx context.Context, paymentID, status, delivery string, deliveryRetry bool) (StatusResult, error)
	Deliver(ctx context.Context, eventID string, newEventID, retry bool) (DeliveryResult, error)
}
