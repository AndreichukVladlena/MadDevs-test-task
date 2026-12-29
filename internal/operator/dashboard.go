package operator

import (
	"context"
	"time"
)

// Dashboard contains only original events. A manual delivery has its own HTTP
// result and does not change the automatic sender's counters.
type DashboardPayment struct {
	PaymentID   string           `json:"payment_id"`
	TopupID     string           `json:"topup_id"`
	AmountCents string           `json:"amount_cents"`
	Status      string           `json:"status"`
	CreatedAt   time.Time        `json:"created_at"`
	Events      []DashboardEvent `json:"events"`
}

type DashboardEvent struct {
	EventID string `json:"event_id"`
	Status  string `json:"status"`
	Mode    string `json:"mode"`
	State   string `json:"state"`
	Tries   int    `json:"tries"`
}

const PageSize = 20

func (o *Operator) Dashboard(ctx context.Context, page int, search string) ([]DashboardPayment, error) {
	// Limit payments before joining their events. Each status has one original.
	rows, err := o.db.QueryContext(ctx, `
  SELECT p.payment_id,p.topup_id::text,p.amount::text,p.status,p.created_at,
         e.event_id,e.status,e.mode,e.delivery_state,e.tries
  FROM (SELECT payment_id,topup_id,amount,status,created_at
        FROM mock.mock_payments
        WHERE $1 = '' OR payment_id LIKE $1 || '%' OR topup_id::text LIKE $1 || '%'
        ORDER BY created_at DESC,payment_id DESC LIMIT $2 OFFSET $3) p
  JOIN mock.mock_events e ON e.payment_id=p.payment_id AND NOT e.is_copy
  ORDER BY p.created_at DESC,p.payment_id DESC,(p.status=e.status) DESC,e.occurred_at DESC`, search, PageSize+1, page*PageSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []DashboardPayment{}
	for rows.Next() {
		var p DashboardPayment
		var e DashboardEvent
		if err := rows.Scan(&p.PaymentID, &p.TopupID, &p.AmountCents, &p.Status, &p.CreatedAt, &e.EventID, &e.Status, &e.Mode, &e.State, &e.Tries); err != nil {
			return nil, err
		}
		if len(list) == 0 || list[len(list)-1].PaymentID != p.PaymentID {
			list = append(list, p)
		}
		last := &list[len(list)-1]
		last.Events = append(last.Events, e)
	}
	return list, rows.Err()
}
