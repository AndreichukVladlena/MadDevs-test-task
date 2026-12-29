package shop

import (
	"context"
	"database/sql"
	"errors"
)

type Order struct {
	ID, Number, Name, Status string
	PriceCents               int64
}

func (s *Shop) CreateOrder(ctx context.Context, owner, key, name string, cents int64) (Order, bool, error) {
	var order Order
	var created bool
	err := transaction(ctx, s.db, func(tx *sql.Tx) error {
		scan := func(row *sql.Row) error {
			return row.Scan(&order.ID, &order.Number, &order.Name, &order.PriceCents, &order.Status)
		}
		err := scan(tx.QueryRowContext(ctx, `
			INSERT INTO shop.orders(owner_id, create_key, name, price)
			VALUES ($1, $2, $3, $4) ON CONFLICT (owner_id, create_key) DO NOTHING
			RETURNING id::text, number::text, name, price, status`, owner, key, name, cents))
		created = err == nil
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// В READ COMMITTED новый запрос уже видит победителя параллельной вставки.
		err = scan(tx.QueryRowContext(ctx, `
			SELECT id::text, number::text, name, price, status FROM shop.orders
			WHERE owner_id=$1 AND create_key=$2`, owner, key))
		if err == nil && (order.Name != name || order.PriceCents != cents) {
			return ErrKeyConflict
		}
		return err
	})
	if err != nil {
		return Order{}, false, err
	}
	return order, created, nil
}
