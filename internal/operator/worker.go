package operator

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"
)

// Run обслуживает очередь одним отправителем. Сигнал ускоряет отправку,
// при его потере или перезапуске достаточно состояния в PostgreSQL.
func (o *Operator) Run(ctx context.Context) error {
	if len(o.secret) != 32 {
		return errors.New("неверная длина ключа мока")
	}
	for ctx.Err() == nil {
		// При остановке между списанием и ответом последнюю попытку уже не повторить.
		_, err := o.db.ExecContext(ctx, `
			UPDATE mock.mock_events
			SET delivery_state='dropped', next_try_at=NULL, stop_reason='last_attempt_unconfirmed'
			WHERE mode='send' AND delivery_state='waiting' AND tries=max_tries`)
		if err != nil {
			waitForDB(ctx)
			continue
		}

		for ctx.Err() == nil {
			job, err := o.claim(ctx)
			if err != nil {
				// В том числе неизвестный результат COMMIT при списании попытки.
				waitForDB(ctx)
				break
			}
			if job.wait > 0 {
				select {
				case <-ctx.Done():
				case <-o.wake:
				case <-time.After(job.wait):
				}
				continue
			}
			result, err := o.send(ctx, job.event)
			if err != nil {
				return err
			}
			// При недоступной БД повторяем запись уже полученного ответа.
			for ctx.Err() == nil && o.finish(ctx, job, result) != nil {
				waitForDB(ctx)
			}
		}
	}
	return nil
}

func waitForDB(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	log.Print("Мок не смог обновить очередь доставок, повтор через секунду")
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
}

type attempt struct {
	event
	number, limit int
	pause         time.Duration
	wait          time.Duration
}

func (o *Operator) claim(ctx context.Context) (attempt, error) {
	const pollInterval = 250 * time.Millisecond
	var job attempt
	err := transaction(ctx, o.db, func(tx *sql.Tx) error {
		job = attempt{}
		var next, now time.Time
		err := tx.QueryRowContext(ctx, `
			SELECT event_id, body, tries+1, max_tries, next_try_at, clock_timestamp()
			FROM mock.mock_events
			WHERE mode='send' AND delivery_state='waiting' AND tries<max_tries
			ORDER BY next_try_at, event_id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(
			&job.id, &job.body, &job.number, &job.limit, &next, &now)
		if errors.Is(err, sql.ErrNoRows) {
			job.wait = pollInterval
			return nil
		}
		if err != nil {
			return err
		}
		if next.After(now) {
			// Просыпаемся к сроку ближайшей отложенной попытки по часам БД.
			job.wait = min(pollInterval, next.Sub(now))
			return nil
		}
		job.pause = backoff(job.number)
		_, err = tx.ExecContext(ctx, `
			UPDATE mock.mock_events
			SET tries=tries+1, next_try_at=clock_timestamp()+$2*interval '1 microsecond'
			WHERE event_id=$1`, job.id, (requestTimeout + job.pause).Microseconds())
		return err
	})
	return job, err
}

func (o *Operator) finish(ctx context.Context, job attempt, result outcome) error {
	state := "delivered"
	var reason *string
	var delay *int64
	if result.Error != nil {
		state, reason = "dropped", result.Error
		if result.temporary && job.number < job.limit {
			micros := max(job.pause, result.after).Microseconds()
			state, reason, delay = "waiting", nil, &micros
		}
	}
	// Номер попытки не даёт запоздалому ответу затереть новый результат.
	_, err := o.db.ExecContext(ctx, `
			UPDATE mock.mock_events
			SET delivery_state=$3, stop_reason=$4, next_try_at=clock_timestamp()+$5*interval '1 microsecond'
			WHERE event_id=$1 AND tries=$2 AND delivery_state='waiting'`, job.id, job.number, state, reason, delay)
	return err
}
