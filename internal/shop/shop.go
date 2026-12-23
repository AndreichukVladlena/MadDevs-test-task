package shop

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type Shop struct {
	db             *sql.DB
	gateway        Gateway
	events, issues chan struct{}
}

var _ Commands = (*Shop)(nil)

func New(db *sql.DB, gateway Gateway) *Shop {
	return &Shop{db: db, gateway: gateway, events: make(chan struct{}, 1), issues: make(chan struct{}, 1)}
}

const requestTimeout = time.Second

type txStarter interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

func transaction(ctx context.Context, db txStarter, fn func(*sql.Tx) error) error {
	return withTransactionRetries(func() error {
		_, err := transactOnce(ctx, db, fn)
		return err
	})
}

func withTransactionRetries(run func() error) error {
	for attempt := 1; ; attempt++ {
		err := run()
		if attempt >= 3 || !retryTransaction(err) {
			return err
		}
	}
}

func transactOnce(ctx context.Context, db txStarter, fn func(*sql.Tx) error) (committing bool, err error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func retryTransaction(err error) bool {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return false
	}
	// При гонке разных кошельков за один payment_id следующий снимок
	// увидит победителя. Проверка привязки запишет расхождение.
	bindingRace := pg.Code == "23505" && pg.ConstraintName == "topups_provider_payment_id_key"
	return bindingRace || pg.Code == "40P01" || pg.Code == "40001"
}

func changeOne(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	r, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("ожидалось изменение одной строки")
	}
	return nil
}

func lockWallet(ctx context.Context, tx *sql.Tx, owner string) (int64, error) {
	var balance int64
	err := tx.QueryRowContext(ctx, "SELECT balance FROM shop.wallets WHERE owner_id=$1 FOR UPDATE", owner).Scan(&balance)
	return balance, err
}

type topup struct {
	id, owner, currency, status, payment string
	amount, balance                      int64
}

// Порядок при обработке результата: работа (у вызывающего), кошелёк,
// повторная проверка владельца на пополнении, затем отметки разбора.
func lockTopup(ctx context.Context, tx *sql.Tx, id string) (topup, error) {
	var t topup
	err := tx.QueryRowContext(ctx, "SELECT owner_id::text FROM shop.topups WHERE id=$1", id).Scan(&t.owner)
	if errors.Is(err, sql.ErrNoRows) {
		return topup{}, nil
	}
	if err != nil {
		return topup{}, err
	}
	t.balance, err = lockWallet(ctx, tx, t.owner)
	if err != nil {
		return topup{}, err
	}
	err = tx.QueryRowContext(ctx, `
		SELECT id::text,amount,currency,status,coalesce(payment_id,'')
		FROM shop.topups WHERE id=$1 AND owner_id=$2 AND provider='mock' FOR UPDATE`, id, t.owner).
		Scan(&t.id, &t.amount, &t.currency, &t.status, &t.payment)
	return t, err
}

func needsReview(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var open bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM shop.issues
		WHERE topup_id=$1 AND resolved_at IS NULL)`, id).Scan(&open)
	return open, err
}
