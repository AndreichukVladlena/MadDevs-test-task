// Package shopapi serves the buyer API and receives signed operator events.
package shopapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"maddevs.test/payments/internal/shop"
)

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var amountPattern = regexp.MustCompile(`^[0-9]+([.,][0-9]{1,2})?$`)

const maxBodyBytes = 8 << 10

type Config struct {
	OwnerID       string
	BuyerToken    string
	WebhookSecret []byte
}

type api struct {
	db       *sql.DB
	commands shop.Commands
	config   Config
	now      func() time.Time
}

// Register mounts buyer and webhook routes on the application's mux.
func Register(mux *http.ServeMux, db *sql.DB, commands shop.Commands, cfg Config) {
	cfg.WebhookSecret = bytes.Clone(cfg.WebhookSecret)
	(&api{db: db, commands: commands, config: cfg, now: time.Now}).register(mux)
}

func registerRoute(mux *http.ServeMux, method, path string, handler http.HandlerFunc) {
	mux.HandleFunc(method+" "+path, func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		handler(w, r.WithContext(ctx))
	})
	mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
		allow := method
		if method == http.MethodGet {
			allow = "GET, HEAD"
		}
		w.Header().Set("Allow", allow)
		writeError(w, 405, "method_not_allowed")
	})
}

func (a *api) register(mux *http.ServeMux) {
	registerRoute(mux, http.MethodGet, "/api/me", a.buyer(a.me))
	registerRoute(mux, http.MethodGet, "/api/topups/{id}", a.buyer(a.getTopup))
	registerRoute(mux, http.MethodPost, "/api/orders", a.buyer(a.createOrder))
	registerRoute(mux, http.MethodPost, "/api/topups", a.buyer(a.createTopup))
	registerRoute(mux, http.MethodPost, "/webhooks/mock", a.webhook)
	for _, path := range []string{"/api", "/api/", "/webhooks", "/webhooks/"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, 404, "not_found")
		})
	}
}

func (a *api) buyer(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tokens := r.Header.Values("X-Demo-Token")
		if len(tokens) != 1 || a.config.BuyerToken == "" ||
			subtle.ConstantTimeCompare([]byte(tokens[0]), []byte(a.config.BuyerToken)) != 1 {
			writeError(w, 401, "unauthorized")
			return
		}
		if r.URL.RawQuery != "" {
			writeError(w, 400, "invalid_request")
			return
		}
		handler(w, r)
	}
}

func (a *api) me(w http.ResponseWriter, r *http.Request) {
	view, err := readSnapshot(r.Context(), a.db, a.config.OwnerID, a.now())
	if err != nil {
		writeError(w, 503, "temporarily_unavailable")
		return
	}
	writeJSON(w, 200, view)
}

func (a *api) getTopup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !uuidV4.MatchString(id) {
		writeError(w, 404, "not_found")
		return
	}
	topup, err := readTopup(r.Context(), a.db, a.config.OwnerID, id, a.now())
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, 404, "not_found")
	case err != nil:
		writeError(w, 503, "temporarily_unavailable")
	default:
		writeJSON(w, 200, topup)
	}
}

func commandKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !isJSON(r) {
		writeError(w, 415, "unsupported_media_type")
		return "", false
	}
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 || !uuidV4.MatchString(keys[0]) {
		writeError(w, 400, "invalid_key")
		return "", false
	}
	return keys[0], true
}

func (a *api) createTopup(w http.ResponseWriter, r *http.Request) {
	key, ok := commandKey(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	fields, ok := objectFields(body, "amount", "currency")
	var amount, currency string
	if err != nil || !ok || !decodeField(fields, "amount", &amount) || !decodeField(fields, "currency", &currency) {
		writeError(w, 400, "invalid_request")
		return
	}
	cents, ok := parseAmount(amount)
	if !ok {
		writeError(w, 422, "invalid_amount")
		return
	}

	// Commands must compare the currency against any existing attempt first.
	id, status, err := a.commands.CreateTopup(r.Context(), a.config.OwnerID, key, cents, currency)
	if err != nil {
		writeCommandError(w, err)
		return
	}
	if !uuidV4.MatchString(id) || (status != 200 && status != 201 && status != 202) {
		writeError(w, 503, "temporarily_unavailable")
		return
	}
	topup, err := readTopup(r.Context(), a.db, a.config.OwnerID, id, a.now())
	if err != nil {
		writeError(w, 503, "temporarily_unavailable")
		return
	}
	w.Header().Set("Location", "/api/topups/"+id)
	writeJSON(w, status, topup)
}

func parseAmount(amount string) (int64, bool) {
	if !amountPattern.MatchString(amount) {
		return 0, false
	}
	whole, fraction, _ := strings.Cut(strings.Replace(amount, ",", ".", 1), ".")
	digits := strings.TrimLeft(whole+fraction+strings.Repeat("0", 2-len(fraction)), "0")
	const limit = "100000000"
	if digits == "" || len(digits) > len(limit) || (len(digits) == len(limit) && digits > limit) {
		return 0, false
	}
	cents, err := strconv.ParseInt(digits, 10, 64)
	return cents, err == nil
}

func isJSON(r *http.Request) bool {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	charset := params["charset"]
	return len(r.Header.Values("Content-Type")) == 1 && err == nil &&
		mediaType == "application/json" && (charset == "" || strings.EqualFold(charset, "utf-8"))
}

// objectFields accepts exact field names and rejects duplicates and trailing values.
func objectFields(body []byte, names ...string) (map[string]json.RawMessage, bool) {
	if !utf8.Valid(body) {
		return nil, false
	}
	allowed := make(map[string]bool, len(names))
	for _, name := range names {
		allowed[name] = true
	}

	fields := make(map[string]json.RawMessage, len(names))
	dec := json.NewDecoder(bytes.NewReader(body))
	open, err := dec.Token()
	if err != nil || open != json.Delim('{') {
		return nil, false
	}
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		if err != nil || !ok || !allowed[name] {
			return nil, false
		}
		delete(allowed, name)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, false
		}
		fields[name] = value
	}
	close, err := dec.Token()
	if err != nil || close != json.Delim('}') {
		return nil, false
	}
	_, err = dec.Token()
	return fields, err == io.EOF
}

func decodeField(fields map[string]json.RawMessage, name string, dst any) bool {
	raw := fields[name]
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null")) && json.Unmarshal(raw, dst) == nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeAttemptError(w, status, code, "")
}

func writeAttemptError(w http.ResponseWriter, status int, code, attemptID string) {
	type detail struct {
		Code      string `json:"code"`
		Retryable bool   `json:"retryable"`
		AttemptID string `json:"attempt_id,omitempty"`
	}
	writeJSON(w, status, struct {
		Error detail `json:"error"`
	}{detail{Code: code, Retryable: status == 503, AttemptID: attemptID}})
}

func writeCommandError(w http.ResponseWriter, err error) {
	status, code := commandError(err)
	writeError(w, status, code)
}

func commandError(err error) (int, string) {
	switch {
	case errors.Is(err, shop.ErrKeyConflict):
		return 409, "key_conflict"
	case errors.Is(err, shop.ErrEventConflict):
		return 409, "event_conflict"
	case errors.Is(err, shop.ErrInvalidAmount):
		return 422, "invalid_amount"
	case errors.Is(err, shop.ErrInvalidCurrency):
		return 422, "invalid_currency"
	case errors.Is(err, shop.ErrBalanceLimit):
		return 422, "balance_limit_exceeded"
	default:
		return 503, "temporarily_unavailable"
	}
}
