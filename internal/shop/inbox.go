package shop

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"time"
)

func (s *Shop) Accept(ctx context.Context, event Delivery, signedAt, receivedAt time.Time, bodySHA256 [32]byte) (bool, error) {
	facts, err := json.Marshal(event)
	if err != nil {
		return false, err
	}
	var duplicate, conflict bool
	err = transaction(ctx, s.db, func(tx *sql.Tx) error {
		duplicate, conflict = false, false
		result, err := tx.ExecContext(ctx, `
			INSERT INTO shop.inbox(id,provider,event_id,received_at,signed_at,facts,body_sha256,next_try_at)
			VALUES(gen_random_uuid(),'mock',$1,$2,$3,$4,$5,clock_timestamp())
			ON CONFLICT(provider,event_id) DO NOTHING`, event.EventID, receivedAt, signedAt, facts, bodySHA256[:])
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 1 {
			return err
		}

		// Отдельная команда видит и конкурирующую вставку. Точный дубль
		// не должен ждать блокировку потребителя на исходной строке.
		var hash []byte
		var originalRef string
		err = tx.QueryRowContext(ctx, `
			SELECT body_sha256,facts->'payment'->>'topup_id' FROM shop.inbox
			WHERE provider='mock' AND event_id=$1`, event.EventID).Scan(&hash, &originalRef)
		if err != nil {
			return err
		}
		if bytes.Equal(hash, bodySHA256[:]) {
			duplicate = true
			return nil
		}
		conflict = true
		t, err := lockTopup(ctx, tx, originalRef)
		if err != nil {
			return err
		}
		return report(ctx, tx, t.id, event.Payment, event.EventID, "event_conflict")
	})
	if err != nil {
		return false, err
	}
	if conflict {
		signal(s.issues)
		return false, ErrEventConflict
	}
	if !duplicate {
		signal(s.events)
	}
	return duplicate, nil
}

func (s *Shop) process(ctx context.Context) (bool, error) {
	var id, result, reason string
	var event Delivery
	var received, started, finished time.Time
	var tries int
	work := func(tx *sql.Tx) error {
		id = ""
		var facts []byte
		err := tx.QueryRowContext(ctx, `
			SELECT id::text,facts,received_at,tries FROM shop.inbox
			WHERE processed_at IS NULL AND next_try_at<=now()
			ORDER BY next_try_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id, &facts, &received, &tries)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Только выбранная работа, без ожидания сигнала, соединения и выборки.
		started = time.Now()
		event = Delivery{}
		if err = json.Unmarshal(facts, &event); err != nil {
			event = Delivery{}
			return err
		}
		result, reason, err = apply(ctx, tx, event.Payment.TopupID, event.Payment, confirmation{inboxID: id, eventID: event.EventID})
		if err != nil {
			return err
		}
		return changeOne(ctx, tx, `
			UPDATE shop.inbox SET processed_at=clock_timestamp(),result=$2
			WHERE id=$1 AND processed_at IS NULL`, id, result)
	}
	// Повтор транзакции может выбрать другое событие. Каждая попытка
	// получает свой интервал, а неизвестный исход COMMIT не даёт credited.
	err := withTransactionRetries(func() error {
		started = time.Time{}
		committing, err := transactOnce(ctx, s.db, work)
		finished = time.Now()
		if !started.IsZero() {
			if err != nil {
				result, reason = "error", "processing_failed"
				if committing {
					reason = "commit_failed"
				}
			}
			event.logProcessing(started, finished, result, reason)
		}
		return err
	})
	if id == "" {
		return false, err
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, err
		}
		// После неизвестного COMMIT условие исключает повтор завершённой работы.
		return true, s.deferEvent(ctx, id, tries)
	}
	if result == "conflict" {
		signal(s.issues)
	}
	log.Printf("shop event_id=%s topup_id=%s payment_id=%s result=%s received_at=%s committed_at=%s",
		event.EventID, event.Payment.TopupID, event.Payment.PaymentID, result, received.UTC().Format(time.RFC3339Nano), finished.UTC().Format(time.RFC3339Nano))
	return true, nil
}

func (s *Shop) deferEvent(ctx context.Context, id string, tries int) error {
	delay := retryDelay(tries + 1)
	r, err := s.db.ExecContext(ctx, `
		UPDATE shop.inbox SET tries=tries+1,next_try_at=clock_timestamp()+$2*interval '1 microsecond'
		WHERE id=$1 AND processed_at IS NULL AND tries=$3`, id, delay.Microseconds(), tries)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var result sql.NullString
		if err = s.db.QueryRowContext(ctx, "SELECT result FROM shop.inbox WHERE id=$1", id).Scan(&result); err != nil {
			return err
		}
		log.Printf("shop inbox_id=%s reread_result=%s", id, result.String)
	} else {
		log.Printf("shop inbox_id=%s processing_failed tries=%d retry_in=%s", id, tries+1, delay)
	}
	return nil
}
