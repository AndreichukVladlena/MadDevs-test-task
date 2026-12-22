package shop

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"

	"maddevs.test/payments/internal/operator"
)

func (s *Shop) CreateTopup(ctx context.Context, ownerID, key string, cents int64, currency string) (string, int, error) {
	if cents < 1 || cents > 100000000 {
		return "", 0, ErrInvalidAmount
	}
	var t topup
	var fresh bool
	err := transaction(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		t, fresh, err = reserve(ctx, tx, ownerID, key, cents, currency)
		return err
	})
	if err != nil {
		return "", 0, err
	}
	if t.payment != "" {
		return t.id, http.StatusOK, nil
	}

	// Локальная ссылка уже видна обработчику раннего вебхука.
	if !fresh {
		found, err := s.lookup(ctx, t.id)
		if err != nil || len(found.Payments)+len(found.Absent) == 0 {
			return t.id, http.StatusAccepted, nil
		}
		switch {
		case len(found.Payments) == 1 && len(found.Absent) == 0:
			return s.attach(ctx, t, found.Payments[0], false, "")
		case len(found.Payments) == 0 && len(found.Absent) == 1 && found.Absent[0] == t.id:
			// Пока шёл поиск, могли прийти вебхук или результат другого запроса.
			bound, open, err := s.recheckAbsent(ctx, t)
			if err != nil {
				return "", 0, err
			}
			if bound {
				return t.id, http.StatusOK, nil
			}
			if open {
				return t.id, http.StatusAccepted, nil
			}
		default:
			return s.attach(ctx, t, operator.Payment{TopupID: t.id}, false, "ambiguous_lookup")
		}
	}
	call, cancel := context.WithTimeout(ctx, requestTimeout)
	p, err := s.gateway.Create(call, operator.CreateRequest{
		TopupID: t.id, OwnerID: t.owner,
		AmountCents: strconv.FormatInt(t.amount, 10), Currency: t.currency,
	})
	cancel()
	if err != nil {
		return t.id, http.StatusAccepted, nil
	}
	return s.attach(ctx, t, p, fresh, "")
}

func (s *Shop) recheckAbsent(ctx context.Context, expected topup) (bound, open bool, err error) {
	err = transaction(ctx, s.db, func(tx *sql.Tx) error {
		t, err := lockTopup(ctx, tx, expected.id)
		if err != nil {
			return err
		}
		if t.owner != expected.owner {
			return sql.ErrNoRows
		}
		bound = t.payment != ""
		open, err = needsReview(ctx, tx, t.id)
		return err
	})
	return bound, open, err
}

func reserve(ctx context.Context, tx *sql.Tx, owner, key string, cents int64, currency string) (topup, bool, error) {
	balance, err := lockWallet(ctx, tx, owner)
	if err != nil {
		return topup{}, false, err
	}
	t := topup{owner: owner, amount: cents, currency: currency}
	err = tx.QueryRowContext(ctx, `
		SELECT id::text,amount,currency,coalesce(payment_id,'')
		FROM shop.topups WHERE owner_id=$1 AND key=$2`, owner, key).Scan(&t.id, &t.amount, &t.currency, &t.payment)
	if err == nil {
		if t.amount != cents || t.currency != currency {
			return topup{}, false, ErrKeyConflict
		}
		return t, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return topup{}, false, err
	}
	if currency != "USD" {
		return topup{}, false, ErrInvalidCurrency
	}

	// sum(bigint) возвращает numeric. Ни один промежуточный итог не ограничен bigint.
	var fits bool
	err = tx.QueryRowContext(ctx, `
		SELECT coalesce(sum(amount),0)+$2::bigint+$3::bigint <= 9223372036854775807
		FROM shop.topups WHERE owner_id=$1 AND status='pending'`, owner, balance, cents).Scan(&fits)
	if err != nil {
		return topup{}, false, err
	}
	if !fits {
		return topup{}, false, ErrBalanceLimit
	}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO shop.topups(id,owner_id,key,amount,currency,provider,created_at,status)
		VALUES(gen_random_uuid(),$1,$2,$3,'USD','mock',clock_timestamp(),'pending') RETURNING id::text`,
		owner, key, cents).Scan(&t.id)
	return t, true, err
}

func (s *Shop) lookup(ctx context.Context, id string) (operator.LookupResult, error) {
	call, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return s.gateway.Lookup(call, []string{id})
}

// Ответ команды (включая поиск при повторе) подтверждает только связь.
func (s *Shop) attach(ctx context.Context, expected topup, p operator.Payment, fresh bool, problem string) (string, int, error) {
	var reason string
	err := transaction(ctx, s.db, func(tx *sql.Tx) error {
		t, err := lockTopup(ctx, tx, expected.id)
		if err != nil {
			return err
		}
		if t.owner != expected.owner {
			return sql.ErrNoRows
		}
		reason = problem
		if reason == "" {
			reason, err = t.check(ctx, tx, p)
			if err != nil {
				return err
			}
		}
		if reason != "" {
			return report(ctx, tx, t.id, p, "", reason)
		}
		return t.bind(ctx, tx, p.PaymentID)
	})
	if err != nil {
		return "", 0, err
	}
	if reason != "" {
		signal(s.issues)
		return expected.id, http.StatusAccepted, nil
	}
	if fresh {
		return expected.id, http.StatusCreated, nil
	}
	return expected.id, http.StatusOK, nil
}
