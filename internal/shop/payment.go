package shop

import (
	"context"
	"database/sql"
	"errors"
)

var _ OrderPayments = (*Shop)(nil)

func (s *Shop) PayOrder(ctx context.Context, ownerID, orderID, key string) (PaymentResult, error) {
	var result PaymentResult
	err := transaction(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		result, err = payOrder(ctx, tx, ownerID, orderID, key)
		return err
	})
	if err != nil {
		return PaymentResult{}, err
	}
	return result, nil
}

func payOrder(ctx context.Context, tx *sql.Tx, owner, orderID, key string) (PaymentResult, error) {
	balance, err := lockWallet(ctx, tx, owner)
	if err != nil {
		return PaymentResult{}, err
	}
	var price int64
	var status string
	var result PaymentResult
	err = tx.QueryRowContext(ctx, `
		SELECT id::text, price, status FROM shop.orders
		WHERE id=$1 AND owner_id=$2 FOR UPDATE`, orderID, owner).Scan(&result.OrderID, &price, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return PaymentResult{}, ErrOrderNotFound
	}
	if err != nil {
		return PaymentResult{}, err
	}

	// Кошелёк упорядочивает и попытки с одним ключом для разных заказов.
	var savedOrder string
	err = tx.QueryRowContext(ctx, `
		SELECT id::text, order_id::text, outcome FROM shop.attempts
		WHERE owner_id=$1 AND key=$2`, owner, key).Scan(&result.AttemptID, &savedOrder, &result.Outcome)
	if err == nil {
		if savedOrder != result.OrderID {
			return PaymentResult{}, ErrKeyConflict
		}
		if result.Outcome == "paid" {
			err = tx.QueryRowContext(ctx, `
				SELECT id::text, -delta FROM shop.ledger
				WHERE attempt_id=$1 AND owner_id=$2 AND order_id=$3 AND source='order'`,
				result.AttemptID, owner, orderID).Scan(&result.MovementID, &result.AmountCents)
		}
		return result, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return PaymentResult{}, err
	}

	switch {
	case status == "paid":
		result.Outcome = "already_paid"
	case balance < price:
		result.Outcome = "insufficient"
	default:
		result.Outcome = "paid"
		if err := changeOne(ctx, tx, `
			UPDATE shop.wallets SET balance=balance-$2
			WHERE owner_id=$1 AND balance >= $2`, owner, price); err != nil {
			return PaymentResult{}, err
		}
	}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO shop.attempts(id,owner_id,order_id,key,decided_at,outcome)
		VALUES(gen_random_uuid(),$1,$2,$3,clock_timestamp(),$4) RETURNING id::text`,
		owner, orderID, key, result.Outcome).Scan(&result.AttemptID)
	if err != nil || result.Outcome != "paid" {
		return result, err
	}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO shop.ledger(id,owner_id,delta,posted_at,source,order_id,attempt_id)
		VALUES(gen_random_uuid(),$1,$2,clock_timestamp(),'order',$3,$4) RETURNING id::text, -delta`,
		owner, -price, orderID, result.AttemptID).Scan(&result.MovementID, &result.AmountCents)
	if err != nil {
		return PaymentResult{}, err
	}
	err = changeOne(ctx, tx, `
		UPDATE shop.orders SET status='paid'
		WHERE id=$1 AND owner_id=$2 AND status='unpaid'`, orderID, owner)
	return result, err
}
