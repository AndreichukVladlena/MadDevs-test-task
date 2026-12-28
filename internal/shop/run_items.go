package shop

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"maddevs.test/payments/internal/operator"
)

func (r *runSession) item(ctx context.Context, id string, fn func(*sql.Tx) error) error {
	return r.persist(ctx, func(tx *sql.Tx) error {
		var todo bool
		err := tx.QueryRowContext(ctx, `
			SELECT i.result='todo' FROM shop.run_items i JOIN shop.runs r ON r.id=i.run_id
			WHERE i.run_id=$1 AND i.topup_id=$2 AND r.status='running' FOR UPDATE OF i`, r.id, id).Scan(&todo)
		if err != nil || !todo {
			return err
		}
		return fn(tx)
	}, "SELECT result<>'todo' FROM shop.run_items WHERE run_id=$1 AND topup_id=$2", r.id, id)
}

func (r *runSession) complete(ctx context.Context, tx *sql.Tx, id, problem string) error {
	return changeOne(ctx, tx, `
		UPDATE shop.run_items SET result=CASE WHEN $3='' THEN 'checked' ELSE 'problem' END,
			reason=nullif($3,''),checked_at=CASE WHEN $3='' THEN clock_timestamp() END
		WHERE run_id=$1 AND topup_id=$2 AND result='todo'`, r.id, id, problem)
}

func (r *runSession) PrepareResume(ctx context.Context, id string) (*operator.CreateRequest, error) {
	var request *operator.CreateRequest
	var reported bool
	err := r.item(ctx, id, func(tx *sql.Tx) error {
		request, reported = nil, false
		t, err := lockTopup(ctx, tx, id)
		if err != nil {
			return err
		}
		if t.payment != "" {
			if r.unbound[id] {
				delete(r.unbound, id)
				return ErrStaleAbsent
			}
			reported = true
			p := operator.Payment{TopupID: t.id, PaymentID: t.payment}
			if err = report(ctx, tx, t.id, p, "", "payment_absent"); err != nil {
				return err
			}
			return r.complete(ctx, tx, id, "payment_absent")
		}
		open, err := needsReview(ctx, tx, id)
		if err != nil {
			return err
		}
		if open {
			return r.complete(ctx, tx, id, "needs_review")
		}
		if r.resumed[t.id] {
			return r.complete(ctx, tx, id, "resume_attempted")
		}
		request = &operator.CreateRequest{
			TopupID: t.id, OwnerID: t.owner, AmountCents: strconv.FormatInt(t.amount, 10), Currency: t.currency,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if request != nil {
		r.resumed[request.TopupID] = true
	}
	if reported {
		signal(r.issues)
	}
	return request, nil
}

func (r *runSession) Record(ctx context.Context, id string, result RunResult) error {
	if (result.Payment == nil) == (result.Problem == "") {
		return errors.New("ожидается платёж либо причина проблемы")
	}
	var reported bool
	err := r.item(ctx, id, func(tx *sql.Tx) error {
		problem := result.Problem
		switch {
		case result.Payment != nil:
			_, reason, err := apply(ctx, tx, id, *result.Payment, confirmation{runID: r.id})
			if err != nil {
				return err
			}
			problem = reason
			reported = reason != ""
		case problem == "ambiguous_lookup" || problem == "payment_mismatch":
			t, err := lockTopup(ctx, tx, id)
			if err != nil {
				return err
			}
			reported = true
			if err = report(ctx, tx, t.id, operator.Payment{TopupID: t.id}, "", problem); err != nil {
				return err
			}
		}
		return r.complete(ctx, tx, id, problem)
	})
	if err == nil && reported {
		signal(r.issues)
	}
	return err
}

func (r *runSession) Unexpected(ctx context.Context, ref, paymentID string) error {
	err := transaction(ctx, r.conn, func(tx *sql.Tx) error {
		var id string
		if err := tx.QueryRowContext(ctx, "SELECT id::text FROM shop.runs WHERE id=$1 AND status='running'", r.id).Scan(&id); err != nil {
			return err
		}
		// Не присваиваем незапрошенный ответ покупателю.
		return report(ctx, tx, "", operator.Payment{TopupID: ref, PaymentID: paymentID}, "", "unexpected_lookup")
	})
	if err == nil {
		signal(r.issues)
	}
	return err
}
