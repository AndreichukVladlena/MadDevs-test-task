package shopapi

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strconv"

	"maddevs.test/payments/internal/shop"
)

// RegisterOrderPayments mounts the buyer's order payment command alongside Register.
func RegisterOrderPayments(mux *http.ServeMux, db *sql.DB, payments shop.OrderPayments, cfg Config) {
	a := api{db: db, config: cfg}
	registerRoute(mux, http.MethodPost, "/api/orders/{id}/pay", a.buyer(func(w http.ResponseWriter, r *http.Request) {
		a.payOrder(w, r, payments)
	}))
}

type paidOrderView struct {
	AttemptID   string `json:"attempt_id"`
	OrderID     string `json:"order_id"`
	Status      string `json:"status"`
	AmountCents string `json:"amount_cents"`
	Currency    string `json:"currency"`
	MovementID  string `json:"movement_id"`
}

func (a *api) payOrder(w http.ResponseWriter, r *http.Request, payments shop.OrderPayments) {
	id := r.PathValue("id")
	if !uuidV4.MatchString(id) {
		writeError(w, 404, "not_found")
		return
	}
	ctx := r.Context()
	ownerID := a.config.OwnerID
	var found bool
	err := a.db.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM shop.orders WHERE owner_id = $1 AND id = $2)`, ownerID, id).Scan(&found)
	if err != nil {
		writeError(w, 503, "temporarily_unavailable")
		return
	}
	if !found {
		writeError(w, 404, "not_found")
		return
	}

	if !isJSON(r) {
		writeError(w, 415, "unsupported_media_type")
		return
	}
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 || !uuidV4.MatchString(keys[0]) {
		writeError(w, 400, "invalid_key")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if _, ok := objectFields(body); err != nil || !ok {
		writeError(w, 400, "invalid_request")
		return
	}

	result, err := payments.PayOrder(ctx, ownerID, id, keys[0])
	switch {
	case errors.Is(err, shop.ErrOrderNotFound):
		writeError(w, 404, "not_found")
	case errors.Is(err, shop.ErrKeyConflict):
		writeError(w, 409, "key_conflict")
	case err != nil:
		writeError(w, 503, "temporarily_unavailable")
	default:
		writePaymentResult(w, result)
	}
}

func writePaymentResult(w http.ResponseWriter, result shop.PaymentResult) {
	switch result.Outcome {
	case "paid":
		writeJSON(w, 200, paidOrderView{
			AttemptID: result.AttemptID, OrderID: result.OrderID, Status: "paid",
			AmountCents: strconv.FormatInt(result.AmountCents, 10), Currency: shopCurrency,
			MovementID: result.MovementID,
		})
	case "insufficient":
		writeAttemptError(w, 409, "insufficient_funds", result.AttemptID)
	case "already_paid":
		writeAttemptError(w, 409, "already_paid", result.AttemptID)
	default:
		writeError(w, 503, "temporarily_unavailable")
	}
}
