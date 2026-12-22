package shopapi

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"maddevs.test/payments/internal/shop"
)

var (
	signaturePattern = regexp.MustCompile(`^v1=[0-9a-f]{64}$`)
	decimalCents     = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
)

func (a *api) webhook(w http.ResponseWriter, r *http.Request) {
	receivedAt := a.now().UTC()
	stamps, signatures := r.Header.Values("X-Mock-Timestamp"), r.Header.Values("X-Mock-Signature")
	if len(stamps) != 1 || len(signatures) != 1 || len(a.config.WebhookSecret) != sha256.Size ||
		!signaturePattern.MatchString(signatures[0]) {
		writeError(w, 401, "invalid_signature")
		return
	}
	stamp, err := strconv.ParseInt(stamps[0], 10, 64)
	if err != nil || stamp < 0 || strconv.FormatInt(stamp, 10) != stamps[0] {
		writeError(w, 401, "invalid_signature")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, 400, "invalid_request")
		return
	}
	mac := hmac.New(sha256.New, a.config.WebhookSecret)
	mac.Write([]byte(stamps[0] + "."))
	mac.Write(body)
	sig, err := hex.DecodeString(signatures[0][len("v1="):])
	if err != nil || !hmac.Equal(mac.Sum(nil), sig) {
		writeError(w, 401, "invalid_signature")
		return
	}
	received := receivedAt.Unix()
	if stamp < received-300 || stamp > received+300 {
		writeError(w, 401, "stale_delivery")
		return
	}
	if !isJSON(r) {
		writeError(w, 415, "unsupported_media_type")
		return
	}
	if r.URL.RawQuery != "" {
		writeError(w, 400, "invalid_request")
		return
	}
	event, status := decodeDelivery(body)
	switch status {
	case 400:
		writeError(w, 400, "invalid_request")
		return
	case 422:
		writeError(w, 422, "invalid_event")
		return
	}

	duplicate, err := a.commands.Accept(r.Context(), event, time.Unix(stamp, 0).UTC(), receivedAt, sha256.Sum256(body))
	if err != nil {
		writeCommandError(w, err)
		return
	}
	status = http.StatusAccepted
	if duplicate {
		status = http.StatusOK
	}
	writeJSON(w, status, struct {
		EventID   string `json:"event_id"`
		Duplicate bool   `json:"duplicate"`
	}{event.EventID, duplicate})
}

func decodeDelivery(body []byte) (shop.Delivery, int) {
	var event shop.Delivery
	if !utf8.Valid(body) || !json.Valid(body) {
		return event, 400
	}
	if bytes.TrimSpace(body)[0] != '{' {
		return event, 422
	}
	fields, ok := objectFields(body, "event_id", "occurred_at", "payment")
	if !ok {
		return event, 400
	}
	if !decodeField(fields, "event_id", &event.EventID) || !uuidV4.MatchString(event.EventID) ||
		!decodeUTC(fields, "occurred_at", &event.OccurredAt) || len(fields["payment"]) == 0 || fields["payment"][0] != '{' {
		return event, 422
	}
	payment, ok := objectFields(fields["payment"], "payment_id", "topup_id", "owner_id", "amount_cents", "currency", "status", "updated_at")
	if !ok {
		return event, 400
	}
	p := &event.Payment
	if !decodeField(payment, "payment_id", &p.PaymentID) || !uuidV4.MatchString(p.PaymentID) ||
		!decodeField(payment, "topup_id", &p.TopupID) || !uuidV4.MatchString(p.TopupID) ||
		!decodeField(payment, "owner_id", &p.OwnerID) || !uuidV4.MatchString(p.OwnerID) ||
		!decodeField(payment, "amount_cents", &p.AmountCents) || !decimalCents.MatchString(p.AmountCents) ||
		!decodeField(payment, "currency", &p.Currency) || p.Currency == "" ||
		!decodeField(payment, "status", &p.Status) || !decodeUTC(payment, "updated_at", &p.UpdatedAt) {
		return event, 422
	}
	switch p.Status {
	case "pending", "authorized", "succeeded", "failed":
		return event, 0
	default:
		return event, 422
	}
}

func decodeUTC(fields map[string]json.RawMessage, name string, dst *time.Time) bool {
	var value string
	if !decodeField(fields, name, &value) || !strings.HasSuffix(value, "Z") {
		return false
	}
	parsed, err := time.Parse(time.RFC3339, value)
	*dst = parsed
	return err == nil
}
