package shop

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"maddevs.test/payments/internal/operator"
)

func report(ctx context.Context, tx *sql.Tx, id string, p operator.Payment, eventID, reason string) error {
	return changeOne(ctx, tx, `
		INSERT INTO shop.issues(id,topup_id,provider,payment_id,claimed_ref,event_id,reason,created_at,next_try_at)
		VALUES(gen_random_uuid(),nullif($1,'')::uuid,'mock',nullif($2,''),CASE WHEN pg_input_is_valid($3,'uuid') THEN $3::uuid END,
		nullif($4,''),$5,clock_timestamp(),
		CASE WHEN $1<>'' OR pg_input_is_valid($3,'uuid') THEN clock_timestamp() END)`, id, p.PaymentID, p.TopupID, eventID, reason)
}

type issue struct {
	id, topupID, ref, reason string
	tries                    int
}

// Один диагност на стенд. Не держим транзакцию и соединение на время
// обращения к оператору. При остановке запись остаётся в очереди.
func (s *Shop) diagnose(ctx context.Context) (bool, error) {
	var i issue
	err := s.db.QueryRowContext(ctx, `
		SELECT id::text,coalesce(topup_id::text,''),coalesce(topup_id,claimed_ref)::text,reason,tries
		FROM shop.issues WHERE resolved_at IS NULL AND next_try_at<=now()
		AND NOT EXISTS (SELECT FROM shop.issues WHERE retry_after_at>now())
		ORDER BY next_try_at,id LIMIT 1`).Scan(&i.id, &i.topupID, &i.ref, &i.reason, &i.tries)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	for attempt := i.tries + 1; ; attempt++ {
		found, err := s.lookup(ctx, i.ref)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err == nil && len(found.Payments)+len(found.Absent) > 0 {
			var current operator.Payment
			if len(found.Payments) == 1 && len(found.Absent) == 0 {
				current = found.Payments[0]
			}
			return true, s.finishCheck(ctx, i, current)
		}
		var classified interface{ Retryable() bool }
		if errors.As(err, &classified) && !classified.Retryable() {
			return true, s.finishCheck(ctx, i, operator.Payment{})
		}
		delay := retryDelay(attempt)
		var pause *int64
		var limited interface{ RetryAfter() time.Duration }
		if errors.As(err, &limited) && limited.RetryAfter() > 0 {
			after := limited.RetryAfter()
			micros := after.Microseconds()
			pause = &micros
			delay = max(delay, after)
		}
		log.Printf("shop issue_id=%s reason=%s lookup_failed attempt=%d retry_in=%s", i.id, i.reason, attempt, delay)
		// Срок оператора общий для диагностики, локальная пауза относится к одной задаче.
		r, err := s.db.ExecContext(ctx, `
			UPDATE shop.issues SET tries=$2,
				next_try_at=clock_timestamp()+$3*interval '1 microsecond',
				retry_after_at=clock_timestamp()+$4*interval '1 microsecond'
			WHERE id=$1 AND resolved_at IS NULL`, i.id, attempt, delay.Microseconds(), pause)
		if err != nil {
			return false, err
		}
		if n, err := r.RowsAffected(); err != nil || n == 0 || attempt%3 == 0 || pause != nil {
			return true, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(delay):
		}
	}
}

// Проверка не применяет финансовый результат. Неизвестная ссылка и
// неподтверждённое соответствие остаются открыты для разбора.
func (s *Shop) finishCheck(ctx context.Context, i issue, p operator.Payment) error {
	var resolved bool
	err := transaction(ctx, s.db, func(tx *sql.Tx) error {
		resolved = false
		if i.topupID != "" && p.TopupID == i.topupID {
			t, err := lockTopup(ctx, tx, i.topupID)
			if err != nil {
				return err
			}
			reason, err := t.check(ctx, tx, p)
			if err != nil {
				return err
			}
			// Промежуточный снимок не подтверждает локальный финал.
			final := p.Status == "succeeded" || p.Status == "failed"
			resolved = reason == "" && i.reason != "balance_limit_exceeded" && (t.status == "pending" || final)
			if resolved {
				var open bool
				err = tx.QueryRowContext(ctx, `
					SELECT resolved_at IS NULL FROM shop.issues
					WHERE id=$1 AND topup_id=$2 FOR UPDATE`, i.id, t.id).Scan(&open)
				if err != nil || !open {
					return err
				}
				if err = t.bind(ctx, tx, p.PaymentID); err != nil {
					return err
				}
			}
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE shop.issues SET next_try_at=NULL,resolved_at=CASE WHEN $2 THEN clock_timestamp() END
			WHERE id=$1 AND resolved_at IS NULL`, i.id, resolved)
		return err
	})
	if err == nil {
		log.Printf("shop issue_id=%s reason=%s resolved=%t", i.id, i.reason, resolved)
	}
	return err
}
