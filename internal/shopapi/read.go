package shopapi

import (
	"context"
	"database/sql"
	"time"
)

const shopCurrency = "USD"
const longPendingSeconds = 90

type topupView struct {
	ID           string     `json:"topup_id"`
	PaymentID    *string    `json:"payment_id"`
	AmountCents  string     `json:"amount_cents"`
	Currency     string     `json:"currency"`
	Status       string     `json:"status"`
	CreatedAt    time.Time  `json:"created_at"`
	AgeSeconds   *int64     `json:"age_seconds"`
	LongPending  bool       `json:"long_pending"`
	NeedsReview  bool       `json:"needs_review"`
	ReviewReason *string    `json:"review_reason"`
	Source       *string    `json:"source"`
	CreditedAt   *time.Time `json:"credited_at"`
	RunID        *string    `json:"run_id"`
}

type orderView struct {
	Number     string `json:"number"`
	Name       string `json:"name"`
	ID         string `json:"order_id"`
	PriceCents string `json:"price_cents"`
	Currency   string `json:"currency"`
	Status     string `json:"status"`
}

type movementView struct {
	ID          string    `json:"movement_id"`
	OccurredAt  time.Time `json:"occurred_at"`
	AmountCents string    `json:"amount_cents"`
	Currency    string    `json:"currency"`
	Source      string    `json:"source"`
	TopupID     *string   `json:"topup_id"`
	PaymentID   *string   `json:"payment_id"`
	OrderID     *string   `json:"order_id"`
	RunID       *string   `json:"run_id"`
}

type snapshot struct {
	OwnerID      string         `json:"owner_id"`
	BalanceCents string         `json:"balance_cents"`
	Currency     string         `json:"currency"`
	Orders       []orderView    `json:"orders"`
	Topups       []topupView    `json:"topups"`
	Movements    []movementView `json:"movements"`
}

const selectTopups = `
SELECT t.id::text, t.payment_id, t.amount::text, t.currency, t.status, t.created_at,
       issue.reason, l.source, l.posted_at, l.run_id::text
FROM shop.topups AS t
LEFT JOIN shop.ledger AS l ON l.topup_id = t.id AND l.owner_id = t.owner_id
LEFT JOIN LATERAL (
    SELECT reason FROM shop.issues
    WHERE topup_id = t.id AND resolved_at IS NULL
    ORDER BY created_at DESC, id DESC
    LIMIT 1
) AS issue ON true
WHERE t.owner_id = $1`

type scanner interface {
	Scan(...any) error
}

func scanTopup(row scanner, now time.Time) (topupView, error) {
	var v topupView
	err := row.Scan(&v.ID, &v.PaymentID, &v.AmountCents, &v.Currency, &v.Status,
		&v.CreatedAt, &v.ReviewReason, &v.Source, &v.CreditedAt, &v.RunID)
	if err != nil {
		return topupView{}, err
	}
	v.CreatedAt = v.CreatedAt.UTC()
	if v.CreditedAt != nil {
		utc := v.CreditedAt.UTC()
		v.CreditedAt = &utc
	}
	v.NeedsReview = v.ReviewReason != nil
	if v.Status == "pending" {
		age := max(0, int64(now.Sub(v.CreatedAt)/time.Second))
		v.AgeSeconds = &age
		v.LongPending = age >= longPendingSeconds
	}
	return v, nil
}

func readTopup(ctx context.Context, db *sql.DB, ownerID, id string, now time.Time) (topupView, error) {
	return scanTopup(db.QueryRowContext(ctx, selectTopups+" AND t.id = $2", ownerID, id), now)
}

func readSnapshot(ctx context.Context, db *sql.DB, ownerID string, now time.Time) (snapshot, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return snapshot{}, err
	}
	defer tx.Rollback()

	v := snapshot{OwnerID: ownerID, Currency: shopCurrency}
	err = tx.QueryRowContext(ctx, "SELECT balance::text FROM shop.wallets WHERE owner_id = $1", ownerID).Scan(&v.BalanceCents)
	if err != nil {
		return snapshot{}, err
	}
	v.Orders, err = readList(ctx, tx, `
SELECT id::text, number::text, name, price::text, status FROM shop.orders
WHERE owner_id = $1 ORDER BY number DESC`, ownerID, func(row *sql.Rows) (orderView, error) {
		order := orderView{Currency: shopCurrency}
		err := row.Scan(&order.ID, &order.Number, &order.Name, &order.PriceCents, &order.Status)
		return order, err
	})
	if err != nil {
		return snapshot{}, err
	}
	v.Topups, err = readList(ctx, tx, selectTopups+" ORDER BY t.created_at DESC, t.id DESC", ownerID,
		func(row *sql.Rows) (topupView, error) { return scanTopup(row, now) })
	if err != nil {
		return snapshot{}, err
	}
	v.Movements, err = readList(ctx, tx, `
SELECT id::text, posted_at, delta::text, source, topup_id::text, payment_id, order_id::text, run_id::text
FROM shop.ledger WHERE owner_id = $1 ORDER BY posted_at DESC, id DESC`, ownerID, func(row *sql.Rows) (movementView, error) {
		m := movementView{Currency: shopCurrency}
		err := row.Scan(&m.ID, &m.OccurredAt, &m.AmountCents, &m.Source, &m.TopupID, &m.PaymentID, &m.OrderID, &m.RunID)
		m.OccurredAt = m.OccurredAt.UTC()
		return m, err
	})
	if err != nil {
		return snapshot{}, err
	}
	return v, tx.Commit()
}

func readList[T any](ctx context.Context, tx *sql.Tx, query, ownerID string, scan func(*sql.Rows) (T, error)) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := []T{}
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}
