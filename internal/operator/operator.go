package operator

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type Operator struct {
	db         *sql.DB
	webhookURL string
	secret     []byte
	client     *http.Client
	wake       chan struct{}
}

var _ Service = (*Operator)(nil)

// New получает фиксированный адрес магазина и декодированный ключ из конфигурации.
func New(db *sql.DB, webhookURL string, secret []byte) *Operator {
	return &Operator{
		db:         db,
		webhookURL: webhookURL,
		secret:     append([]byte(nil), secret...),
		wake:       make(chan struct{}, 1),
		client: &http.Client{
			Timeout:       requestTimeout,
			Transport:     &http.Transport{DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func transaction(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	for i := 1; ; i++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if err = fn(tx); err == nil {
			err = tx.Commit()
		} else {
			tx.Rollback()
		}
		var pg *pgconn.PgError
		if i >= 3 || !errors.As(err, &pg) || (pg.Code != "40001" && pg.Code != "40P01") {
			return err
		}
	}
}

const columns = "payment_id, topup_id::text, owner_id::text, amount::text, currency, status, updated_at"

func scanPayment(row interface{ Scan(...any) error }) (Payment, error) {
	var p Payment
	err := row.Scan(&p.PaymentID, &p.TopupID, &p.OwnerID, &p.AmountCents, &p.Currency, &p.Status, &p.UpdatedAt)
	p.UpdatedAt = p.UpdatedAt.UTC()
	return p, err
}

func (o *Operator) Create(ctx context.Context, req CreateRequest) (Payment, bool, error) {
	var p Payment
	var created bool
	err := transaction(ctx, o.db, func(tx *sql.Tx) error {
		// Для занятого ключа сначала сравниваем параметры, включая неподдерживаемую валюту.
		var err error
		p, err = scanPayment(tx.QueryRowContext(ctx, `
			INSERT INTO mock.mock_payments
			(payment_id, topup_id, owner_id, amount, currency, status, created_at, updated_at)
			SELECT gen_random_uuid()::text, $1::uuid, $2::uuid, $3::bigint, $4, 'pending', now(), now()
			WHERE NOT EXISTS (SELECT FROM mock.mock_payments WHERE topup_id=$1)
			ON CONFLICT (topup_id) DO NOTHING RETURNING `+columns, req.TopupID, req.OwnerID, req.AmountCents, req.Currency))
		created = err == nil
		if created {
			// У pending тоже есть исходный снимок для повтора текущего состояния.
			_, err = saveEvent(ctx, tx, snapshot{Payment: p, OccurredAt: p.UpdatedAt}, false, "hold", false)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// После конкурентной вставки нужен новый снимок READ COMMITTED.
		p, err = scanPayment(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM mock.mock_payments WHERE topup_id=$1", req.TopupID))
		if err == nil && (req.OwnerID != p.OwnerID || req.AmountCents != p.AmountCents || req.Currency != p.Currency) {
			return ErrKeyConflict
		}
		return err
	})
	if err != nil {
		return Payment{}, false, err
	}
	return p, created, nil
}

var errInvalidBatch = errors.New("invalid_batch")

func (o *Operator) Lookup(ctx context.Context, ids []string) (LookupResult, error) {
	if len(ids) < 1 || len(ids) > 25 {
		return LookupResult{}, errInvalidBatch
	}
	missing := make(map[string]bool, len(ids))
	for _, id := range ids {
		if missing[id] {
			return LookupResult{}, errInvalidBatch
		}
		missing[id] = true
	}
	rows, err := o.db.QueryContext(ctx, "SELECT "+columns+" FROM mock.mock_payments WHERE topup_id=ANY($1::text[]::uuid[])", ids)
	if err != nil {
		return LookupResult{}, err
	}
	defer rows.Close()
	res := LookupResult{Payments: []Payment{}, Absent: []string{}}
	for rows.Next() {
		p, err := scanPayment(rows)
		if err != nil {
			return LookupResult{}, err
		}
		res.Payments = append(res.Payments, p)
		delete(missing, p.TopupID)
	}
	if err := rows.Err(); err != nil {
		return LookupResult{}, err
	}
	for _, id := range ids {
		if missing[id] {
			res.Absent = append(res.Absent, id)
		}
	}
	return res, nil
}

func (o *Operator) SetStatus(ctx context.Context, paymentID, status, delivery string, deliveryRetry bool) (StatusResult, error) {
	var result StatusResult
	var changed bool
	err := transaction(ctx, o.db, func(tx *sql.Tx) error {
		p, err := scanPayment(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM mock.mock_payments WHERE payment_id=$1 FOR UPDATE", paymentID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		changed = p.Status != status
		if !changed {
			result.Payment = p
			return tx.QueryRowContext(ctx, `
				SELECT event_id FROM mock.mock_events
				WHERE payment_id=$1 AND status=$2 AND NOT is_copy`, paymentID, status).Scan(&result.EventID)
		}
		if p.Status == "succeeded" || p.Status == "failed" {
			return ErrFinalStateConflict
		}
		if status != "succeeded" && status != "failed" && !(p.Status == "pending" && status == "authorized") {
			return ErrInvalidTransition
		}
		result.Payment, err = scanPayment(tx.QueryRowContext(ctx, `
			UPDATE mock.mock_payments SET status=$2, updated_at=clock_timestamp()
			WHERE payment_id=$1 RETURNING `+columns, paymentID, status))
		if err != nil {
			return err
		}
		ev, err := saveEvent(ctx, tx, snapshot{Payment: result.Payment, OccurredAt: result.Payment.UpdatedAt}, false, delivery, deliveryRetry)
		result.EventID = ev.id
		return err
	})
	if err != nil {
		return StatusResult{}, err
	}
	if changed && delivery == "send" {
		select {
		case o.wake <- struct{}{}:
		default:
		}
	}
	return result, nil
}

type snapshot struct {
	EventID    string    `json:"event_id"`
	OccurredAt time.Time `json:"occurred_at"`
	Payment    Payment   `json:"payment"`
}

type event struct {
	id   string
	body []byte
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func saveEvent(ctx context.Context, db executor, s snapshot, isCopy bool, mode string, retry bool) (event, error) {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	s.EventID = fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	body, err := json.Marshal(s)
	if err != nil {
		return event{}, err
	}
	ev := event{s.EventID, body}
	state, budget := "dropped", 0
	reason := &mode
	var next *time.Time
	if mode == "send" {
		state, budget, reason, next = "waiting", attemptLimit(retry), nil, &s.OccurredAt
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO mock.mock_events
		(event_id, payment_id, is_copy, status, occurred_at, body, mode, delivery_state, max_tries, next_try_at, stop_reason)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		ev.id, s.Payment.PaymentID, isCopy, s.Payment.Status, s.OccurredAt, body, mode, state, budget, next, reason)
	return ev, err
}
