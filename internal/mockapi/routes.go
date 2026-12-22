package mockapi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"maddevs.test/payments/internal/operator"
)

func (a *api) create(w http.ResponseWriter, r *http.Request) {
	var req operator.CreateRequest
	if !readCommand(w, r, &req, "topup_id", "owner_id", "amount_cents", "currency") {
		return
	}
	if !uuidV4.MatchString(req.TopupID) || !uuidV4.MatchString(req.OwnerID) {
		writeError(w, 400, "invalid_request")
		return
	}
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 || keys[0] != req.TopupID {
		writeError(w, 400, "invalid_key")
		return
	}
	code := ""
	switch {
	case !cents.MatchString(req.AmountCents):
		code = "invalid_amount"
	case req.Currency != "USD":
		code = "invalid_currency"
	}
	if code != "" {
		// Под занятым ключом даже неподдерживаемое новое значение означает конфликт.
		result, err := a.service.Lookup(r.Context(), []string{req.TopupID})
		if err != nil {
			writeServiceError(w, err)
		} else if len(result.Payments) != 0 {
			writeError(w, 409, "key_conflict")
		} else {
			writeError(w, 422, code)
		}
		return
	}

	payment, created, err := a.service.Create(r.Context(), req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	mode, resume := a.faults.createAction()
	switch mode {
	case "disconnect":
		// net/http прерывает ответ без тела и статуса, в том числе по HTTP/2.
		panic(http.ErrAbortHandler)
	case "wait":
		if !waitFor(r.Context(), resume, createWaitTimeout) {
			writeError(w, 503, "temporarily_unavailable")
			return
		}
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	payment.UpdatedAt = payment.UpdatedAt.UTC()
	writeJSON(w, status, payment)
}

func (a *api) lookup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TopupIDs []string `json:"topup_ids"`
	}
	if !readCommand(w, r, &req, "topup_ids") {
		return
	}
	if len(req.TopupIDs) < 1 || len(req.TopupIDs) > 25 {
		writeError(w, 422, "invalid_batch")
		return
	}
	seen := make(map[string]bool, len(req.TopupIDs))
	for _, id := range req.TopupIDs {
		if seen[id] || !uuidV4.MatchString(id) {
			writeError(w, 422, "invalid_batch")
			return
		}
		seen[id] = true
	}

	p, mode := a.faults.lookupAction(r.Context())
	if p == nil {
		writeError(w, 503, "temporarily_unavailable")
		return
	}
	switch mode {
	case "timeout":
		waitFor(r.Context(), nil, lookupTimeout)
		writeError(w, 503, "temporarily_unavailable")
		return
	case "unavailable", "limited":
		if p.RetryAfterSeconds != nil {
			w.Header().Set("Retry-After", strconv.FormatInt(*p.RetryAfterSeconds, 10))
		}
		if mode == "limited" {
			writeError(w, 429, "rate_limited")
		} else {
			writeError(w, 503, "temporarily_unavailable")
		}
		return
	}

	result, err := a.service.Lookup(r.Context(), req.TopupIDs)
	if mode == "normal" && p.Lookup != "normal" {
		a.faults.completeLookup(p, err == nil)
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if mode == "omit_last" {
		last := req.TopupIDs[len(req.TopupIDs)-1]
		result.Payments = slices.DeleteFunc(slices.Clone(result.Payments), func(payment operator.Payment) bool {
			return payment.TopupID == last
		})
		result.Absent = slices.DeleteFunc(slices.Clone(result.Absent), func(id string) bool { return id == last })
	}
	// В ответе оба поля всегда массивы, в том числе при пустом результате.
	payments := make([]operator.Payment, len(result.Payments))
	for i, payment := range result.Payments {
		payment.UpdatedAt = payment.UpdatedAt.UTC()
		payments[i] = payment
	}
	result.Payments = payments
	if result.Absent == nil {
		result.Absent = []string{}
	}
	writeJSON(w, 200, result)
}

func (a *api) setStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("payment_id")
	if !uuidV4.MatchString(id) {
		writeError(w, 400, "invalid_request")
		return
	}
	var req struct {
		Status   string `json:"status"`
		Delivery string `json:"delivery"`
	}
	if !readCommand(w, r, &req, "status", "delivery") {
		return
	}
	if !slices.Contains([]string{"pending", "authorized", "succeeded", "failed"}, req.Status) ||
		!slices.Contains([]string{"send", "hold", "drop"}, req.Delivery) {
		writeError(w, 422, "invalid_event")
		return
	}
	result, err := a.service.SetStatus(r.Context(), id, req.Status, req.Delivery, a.faults.deliveryRetry())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	result.Payment.UpdatedAt = result.Payment.UpdatedAt.UTC()
	writeJSON(w, 200, result)
}

// Запас на три попытки по 1 с и два ожидания Retry-After по 6 с.
// Оставляем ещё секунду на запись результата.
const deliveryRetryTimeout = 15 * time.Second

func (a *api) deliver(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("event_id")
	if !uuidV4.MatchString(id) {
		writeError(w, 400, "invalid_request")
		return
	}
	var req struct {
		NewEventID bool `json:"new_event_id"`
		Retry      bool `json:"retry"`
	}
	if !readCommand(w, r, &req, "new_event_id", "retry") {
		return
	}
	ctx := r.Context()
	if req.Retry {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, deliveryRetryTimeout)
		defer cancel()
		err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(deliveryRetryTimeout + time.Second))
		if err != nil && !errors.Is(err, http.ErrNotSupported) {
			writeServiceError(w, err)
			return
		}
	}
	result, err := a.service.Deliver(ctx, id, req.NewEventID, req.Retry)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, 200, result)
}
