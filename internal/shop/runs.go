package shop

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

var _ ReconcileStore = (*Shop)(nil)

// Ключ (435017,1) занят миграциями. Регистрация короткая, второй
// ключ принадлежит физической сессии даже между транзакциями.
const (
	registerLock = "SELECT pg_advisory_xact_lock(435017,2)"
	tryRunLock   = "SELECT pg_try_advisory_lock(435017,3)"
	unlockRun    = "SELECT pg_advisory_unlock(435017,3)"
)

type runSession struct {
	conn    *sql.Conn
	id      string
	issues  chan struct{}
	resumed map[string]bool
	unbound map[string]bool
	locked  bool
}

func (s *Shop) RecoverRuns(ctx context.Context) error {
	_, _, err := s.register(ctx, "")
	return err
}

func (s *Shop) BeginRun(ctx context.Context, trigger string) (string, RunSession, error) {
	if trigger == "" {
		return "", nil, errors.New("не задан инициатор сверки")
	}
	return s.register(ctx, trigger)
}

var errRunClosing = errors.New("запуск закрыт, ключ ещё занят")

func (s *Shop) register(ctx context.Context, trigger string) (string, RunSession, error) {
	for attempt := 1; ; attempt++ {
		id, session, err := s.registerOnce(ctx, trigger)
		if attempt >= 5 || (!errors.Is(err, errRunClosing) && !retryTransaction(err)) {
			return id, session, err
		}
		// Владелец мог закрыть запуск между проверкой ключа и чтением.
		// Ждём вне транзакции и без соединения.
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * 10 * time.Millisecond):
		}
	}
}

func (s *Shop) registerOnce(ctx context.Context, trigger string) (id string, session RunSession, err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return "", nil, err
	}
	r := &runSession{conn: conn, issues: s.issues}
	defer func() {
		if session == nil {
			err = errors.Join(err, r.Close())
		}
	}()
	// При повторе обязательно выйти из сессии: повторный захват ключа
	// на том же соединении увеличил бы счётчик блокировки.
	_, err = transactOnce(ctx, conn, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, registerLock); err != nil {
			return err
		}
		// При потере ответа считаем, что ключ мог быть получен.
		r.locked = true
		if err := tx.QueryRowContext(ctx, tryRunLock).Scan(&r.locked); err != nil {
			return err
		}
		if !r.locked {
			err := tx.QueryRowContext(ctx, "SELECT id::text FROM shop.runs WHERE status='running'").Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return errRunClosing
			}
			return err
		}
		var previous string
		err := tx.QueryRowContext(ctx, "SELECT id::text FROM shop.runs WHERE status='running' FOR UPDATE").Scan(&previous)
		if err == nil {
			if err = finishRun(ctx, tx, previous, true, ""); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if trigger == "" {
			return nil
		}
		err = tx.QueryRowContext(ctx, `
			INSERT INTO shop.runs(id,trigger_kind,started_at,status)
			VALUES(gen_random_uuid(),$1,clock_timestamp(),'running') RETURNING id::text`, trigger).Scan(&id)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO shop.run_items(run_id,topup_id,position,result)
			SELECT $1,t.id,row_number() OVER (ORDER BY old.position NULLS LAST,t.created_at,t.id),'todo'
			FROM shop.topups t LEFT JOIN shop.run_items old ON old.topup_id=t.id AND old.result='todo'
				AND old.run_id=(SELECT id FROM shop.runs WHERE finished_at IS NOT NULL
				                ORDER BY started_at DESC,id DESC LIMIT 1)
			WHERE t.status='pending'`, id)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	if !r.locked || trigger == "" {
		return id, nil, nil
	}
	r.id, r.resumed = id, make(map[string]bool)
	r.unbound = make(map[string]bool)
	return id, r, nil
}

func (r *runSession) Close() error {
	if !r.locked {
		return r.conn.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var released bool
	err := r.conn.QueryRowContext(ctx, unlockRun).Scan(&released)
	if err == nil && released {
		return r.conn.Close()
	}
	// Conn.Close сам по себе вернул бы потенциально занятую сессию в пул.
	// ErrBadConn заставляет database/sql выбросить физическое соединение.
	if err == nil {
		err = errors.New("не подтверждено снятие блокировки сверки")
	}
	_ = r.conn.Raw(func(any) error { return driver.ErrBadConn })
	return err
}

func (r *runSession) Next(ctx context.Context, after int64, limit int) ([]RunItem, error) {
	rows, err := r.conn.QueryContext(ctx, `
		SELECT i.position,i.topup_id::text,t.payment_id IS NULL
		FROM shop.run_items i JOIN shop.topups t ON t.id=i.topup_id
		WHERE i.run_id=$1 AND i.position>$2 ORDER BY i.position LIMIT $3`, r.id, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []RunItem
	for rows.Next() {
		var item RunItem
		var unbound bool
		if err = rows.Scan(&item.Position, &item.TopupID, &unbound); err != nil {
			return nil, err
		}
		if unbound {
			r.unbound[item.TopupID] = true
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *runSession) RetryUntil(ctx context.Context) (time.Time, error) {
	var until sql.NullTime
	err := r.conn.QueryRowContext(ctx, "SELECT max(retry_after_at) FROM shop.runs").Scan(&until)
	return until.Time, err
}

// При неизвестном исходе COMMIT перечитываем результат по ключу на том же
// соединении. Если оно потеряно, продолжить сможет только новый запуск.
func (r *runSession) persist(ctx context.Context, write func(*sql.Tx) error, verify string, args ...any) error {
	for attempt := 1; ; attempt++ {
		committing, err := transactOnce(ctx, r.conn, write)
		if err == nil || ctx.Err() != nil {
			return err
		}
		var pg *pgconn.PgError
		if committing && !errors.As(err, &pg) {
			var done bool
			if readErr := r.conn.QueryRowContext(ctx, verify, args...).Scan(&done); readErr != nil {
				return errors.Join(err, readErr)
			}
			if done {
				return nil
			}
		} else if !retryTransaction(err) {
			return err
		}
		if attempt >= 3 {
			return err
		}
	}
}

func (r *runSession) DeferUntil(ctx context.Context, until time.Time) error {
	// PostgreSQL хранит микросекунды. Не сокращаем паузу округлением.
	until = until.Add(time.Microsecond - time.Nanosecond).Truncate(time.Microsecond)
	return r.persist(ctx, func(tx *sql.Tx) error {
		return changeOne(ctx, tx, `UPDATE shop.runs SET retry_after_at=greatest(retry_after_at,$2)
			WHERE id=$1 AND status='running'`, r.id, until)
	}, "SELECT coalesce(retry_after_at >= $2,false) FROM shop.runs WHERE id=$1", r.id, until)
}

func (r *runSession) Finish(ctx context.Context, reason string) error {
	return r.persist(ctx, func(tx *sql.Tx) error {
		return finishRun(ctx, tx, r.id, false, reason)
	}, "SELECT status<>'running' FROM shop.runs WHERE id=$1", r.id)
}

func finishRun(ctx context.Context, tx *sql.Tx, id string, interrupted bool, reason string) error {
	return changeOne(ctx, tx, `
		WITH totals AS (
			SELECT count(*) planned, count(*) FILTER (WHERE result='checked') checked
			FROM shop.run_items WHERE run_id=$1
		)
		UPDATE shop.runs SET finished_at=clock_timestamp(), interrupted=$2,
			status=CASE WHEN checked=planned THEN 'success' WHEN checked>0 THEN 'partial' ELSE 'error' END,
			reason=CASE WHEN checked=planned AND NOT $2 THEN NULL ELSE
				coalesce(nullif($3,''),(SELECT reason FROM shop.run_items WHERE run_id=$1 AND result='problem'
						ORDER BY position LIMIT 1),CASE WHEN $2 THEN 'interrupted' ELSE 'unprocessed' END) END
		FROM totals WHERE id=$1 AND status='running'`, id, interrupted, reason)
}
