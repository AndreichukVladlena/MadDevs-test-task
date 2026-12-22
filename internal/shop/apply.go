package shop

import (
	"context"
	"database/sql"
	"math"
	"strconv"

	"maddevs.test/payments/internal/operator"
)

func (t topup) check(ctx context.Context, tx *sql.Tx, p operator.Payment) (string, error) {
	switch {
	case t.id == "":
		return "unknown_topup", nil
	case p.TopupID != t.id:
		return "reference_mismatch", nil
	case p.OwnerID != t.owner:
		return "owner_mismatch", nil
	case p.Currency != "USD" || p.Currency != t.currency:
		return "currency_mismatch", nil
	case p.AmountCents != strconv.FormatInt(t.amount, 10):
		return "amount_mismatch", nil
	case p.PaymentID == "" || (t.payment != "" && p.PaymentID != t.payment):
		return "payment_mismatch", nil
	}
	switch p.Status {
	case "pending", "authorized":
	case "succeeded":
		if t.status == "rejected" {
			return "final_state_conflict", nil
		}
	case "failed":
		if t.status == "credited" {
			return "final_state_conflict", nil
		}
	default:
		return "invalid_status", nil
	}
	if t.payment == "" {
		var taken bool
		err := tx.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT FROM shop.topups WHERE provider='mock' AND payment_id=$1)`, p.PaymentID).Scan(&taken)
		if err != nil {
			return "", err
		}
		if taken {
			return "payment_in_use", nil
		}
	}
	return "", nil
}

func (t topup) bind(ctx context.Context, tx *sql.Tx, id string) error {
	if t.payment != "" {
		return nil
	}
	return changeOne(ctx, tx, "UPDATE shop.topups SET payment_id=$2 WHERE id=$1 AND payment_id IS NULL", t.id, id)
}

type confirmation struct {
	inboxID, eventID, runID string
}

// apply выполняется в транзакции вызывающего после блокировки работы.
// Возвращает исход и при конфликте причину для позиции сверки.
// Форму ссылок источника дополнительно проверяет ledger_shape.
func apply(ctx context.Context, tx *sql.Tx, ref string, p operator.Payment, source confirmation) (string, string, error) {
	t, err := lockTopup(ctx, tx, ref)
	if err != nil {
		return "", "", err
	}
	reason, err := t.check(ctx, tx, p)
	if err != nil {
		return "", "", err
	}
	if reason != "" {
		return "conflict", reason, report(ctx, tx, t.id, p, source.eventID, reason)
	}
	if t.status != "pending" {
		return "duplicate", "", nil
	}
	if source.inboxID != "" {
		open, err := needsReview(ctx, tx, t.id)
		if err != nil {
			return "", "", err
		}
		if open {
			return "conflict", "needs_review", nil
		}
	}
	if p.Status == "succeeded" && t.balance > math.MaxInt64-t.amount {
		return "conflict", "balance_limit_exceeded", report(ctx, tx, t.id, p, source.eventID, "balance_limit_exceeded")
	}
	if source.runID != "" {
		// Подтверждена связь именно ожидающего пополнения. Не трогаем
		// неизвестные ссылки, конфликты финалов и ошибки предела баланса.
		_, err = tx.ExecContext(ctx, `
			UPDATE shop.issues SET resolved_at=clock_timestamp(),next_try_at=NULL
			WHERE topup_id=$1 AND resolved_at IS NULL
				AND reason NOT IN ('final_state_conflict','balance_limit_exceeded')`, t.id)
		if err != nil {
			return "", "", err
		}
	}
	if err = t.bind(ctx, tx, p.PaymentID); err != nil {
		return "", "", err
	}
	switch p.Status {
	case "failed":
		return "rejected", "", changeOne(ctx, tx, "UPDATE shop.topups SET status='rejected' WHERE id=$1 AND status='pending'", t.id)
	case "succeeded":
		return "credited", "", t.credit(ctx, tx, p.PaymentID, source)
	default:
		// check уже исключил неизвестные статусы.
		return "pending", "", nil
	}
}

func (t topup) credit(ctx context.Context, tx *sql.Tx, paymentID string, source confirmation) error {
	if err := changeOne(ctx, tx, `
		UPDATE shop.wallets SET balance=balance+$2
		WHERE owner_id=$1 AND balance<=9223372036854775807-$2::bigint`, t.owner, t.amount); err != nil {
		return err
	}
	if err := changeOne(ctx, tx, `
		INSERT INTO shop.ledger(id,owner_id,delta,posted_at,source,topup_id,provider,payment_id,inbox_id,run_id)
		VALUES(gen_random_uuid(),$1,$2,clock_timestamp(),
		CASE WHEN $5='' THEN 'reconciliation' ELSE 'webhook' END,
		$3,'mock',$4,nullif($5,'')::uuid,nullif($6,'')::uuid)`,
		t.owner, t.amount, t.id, paymentID, source.inboxID, source.runID); err != nil {
		return err
	}
	return changeOne(ctx, tx, "UPDATE shop.topups SET status='credited' WHERE id=$1 AND status='pending'", t.id)
}
