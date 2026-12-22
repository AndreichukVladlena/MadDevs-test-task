package shopapi

import (
	"context"
	"database/sql"
	"time"
)

type opsRun struct {
	RunID       string        `json:"run_id"`
	Trigger     string        `json:"trigger"`
	StartedAt   time.Time     `json:"started_at"`
	FinishedAt  *time.Time    `json:"finished_at"`
	Status      string        `json:"status"`
	Interrupted bool          `json:"interrupted"`
	Planned     int64         `json:"planned"`
	Checked     int64         `json:"checked"`
	Recovered   int           `json:"recovered"`
	Problematic int64         `json:"problematic"`
	Unprocessed int64         `json:"unprocessed"`
	Reason      *string       `json:"reason"`
	Recoveries  []opsRecovery `json:"recoveries"`
}

type opsRecovery struct {
	TopupID     string    `json:"topup_id"`
	PaymentID   string    `json:"payment_id"`
	MovementID  string    `json:"movement_id"`
	AmountCents string    `json:"amount_cents"`
	Currency    string    `json:"currency"`
	CreditedAt  time.Time `json:"credited_at"`
}

func readOpsRuns(ctx context.Context, db *sql.DB, id string) ([]opsRun, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	runs, err := readList(ctx, tx, `
SELECT r.id::text, r.trigger_kind, r.started_at, r.finished_at, r.status, r.interrupted, r.reason,
       counts.planned, counts.checked, counts.problematic, counts.unprocessed
FROM shop.runs AS r
CROSS JOIN LATERAL (
    SELECT count(*) AS planned,
           count(*) FILTER (WHERE result = 'checked') AS checked,
           count(*) FILTER (WHERE result = 'problem') AS problematic,
           count(*) FILTER (WHERE result = 'todo') AS unprocessed
    FROM shop.run_items WHERE run_id = r.id
) AS counts
WHERE (NULLIF($1, '') IS NULL OR r.id = NULLIF($1, '')::uuid)
ORDER BY r.started_at DESC, r.id DESC`, id, scanOpsRun)
	if err != nil || len(runs) == 0 {
		return runs, err
	}

	byID := make(map[string]*opsRun, len(runs))
	for i := range runs {
		byID[runs[i].RunID] = &runs[i]
	}
	rows, err := tx.QueryContext(ctx, `
SELECT run_id::text, topup_id::text, payment_id, id::text, delta::text, posted_at
FROM shop.ledger
WHERE run_id IS NOT NULL AND source = 'reconciliation' AND delta > 0
  AND (NULLIF($1, '') IS NULL OR run_id = NULLIF($1, '')::uuid)
ORDER BY run_id, posted_at, id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var runID string
		recovery := opsRecovery{Currency: shopCurrency}
		if err := rows.Scan(&runID, &recovery.TopupID, &recovery.PaymentID, &recovery.MovementID,
			&recovery.AmountCents, &recovery.CreditedAt); err != nil {
			return nil, err
		}
		recovery.CreditedAt = recovery.CreditedAt.UTC()
		run := byID[runID]
		run.Recoveries = append(run.Recoveries, recovery)
		run.Recovered = len(run.Recoveries)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return runs, tx.Commit()
}

func scanOpsRun(row *sql.Rows) (opsRun, error) {
	run := opsRun{Recoveries: []opsRecovery{}}
	err := row.Scan(&run.RunID, &run.Trigger, &run.StartedAt, &run.FinishedAt,
		&run.Status, &run.Interrupted, &run.Reason, &run.Planned, &run.Checked,
		&run.Problematic, &run.Unprocessed)
	run.StartedAt = run.StartedAt.UTC()
	if run.FinishedAt != nil {
		utc := run.FinishedAt.UTC()
		run.FinishedAt = &utc
	}
	return run, err
}
