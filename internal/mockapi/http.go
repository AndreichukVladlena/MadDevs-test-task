package mockapi

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"maddevs.test/payments/internal/operator"
)

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var cents = regexp.MustCompile(`^([1-9][0-9]{0,7}|100000000)$`)

type api struct {
	service operator.Service
	faults  faultState
}

func Register(mux *http.ServeMux, service operator.Service, serviceToken, testToken string) {
	a := &api{service: service, faults: newFaultState()}
	register := func(method, path, token, otherToken string, handler http.HandlerFunc) {
		mux.HandleFunc(method+" "+path, func(w http.ResponseWriter, r *http.Request) {
			values := r.Header.Values("X-Demo-Token")
			if len(values) != 1 || !matchesToken(values[0], token) {
				if len(values) == 1 && matchesToken(values[0], otherToken) {
					writeError(w, 403, "forbidden")
				} else {
					writeError(w, 401, "unauthorized")
				}
				return
			}
			handler(w, r)
		})
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Allow", method)
			writeError(w, 405, "method_not_allowed")
		})
	}
	register("POST", "/payments", serviceToken, testToken, a.create)
	register("POST", "/payments/lookup", serviceToken, testToken, a.lookup)
	if testToken != "" {
		register("GET", "/test/dashboard", testToken, serviceToken, a.dashboard)
		register("POST", "/test/payments/{payment_id}/status", testToken, serviceToken, a.setStatus)
		register("POST", "/test/events/{event_id}/deliver", testToken, serviceToken, a.deliver)
		register("PUT", "/test/faults", testToken, serviceToken, a.setFaults)
	}
}

func matchesToken(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code string) {
	type detail struct {
		Code      string `json:"code"`
		Retryable bool   `json:"retryable"`
	}
	writeJSON(w, status, struct {
		Error detail `json:"error"`
	}{detail{Code: code, Retryable: status == 429 || status == 503}})
}

func writeServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, operator.ErrNotFound):
		writeError(w, 404, "not_found")
	case errors.Is(err, operator.ErrKeyConflict):
		writeError(w, 409, "key_conflict")
	case errors.Is(err, operator.ErrFinalStateConflict):
		writeError(w, 409, "final_state_conflict")
	case errors.Is(err, operator.ErrInvalidTransition):
		writeError(w, 422, "invalid_event")
	default:
		writeError(w, 503, "temporarily_unavailable")
	}
}

func readCommand(w http.ResponseWriter, r *http.Request, dst any, fields ...string) bool {
	values := r.Header.Values("Content-Type")
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	charset := params["charset"]
	if len(values) != 1 || err != nil || mediaType != "application/json" || (charset != "" && !strings.EqualFold(charset, "utf-8")) {
		writeError(w, 415, "unsupported_media_type")
		return false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	if err != nil || !utf8.Valid(body) || !validObject(body, fields) || json.Unmarshal(body, dst) != nil {
		writeError(w, 400, "invalid_request")
		return false
	}
	return true
}

func validObject(body []byte, fields []string) bool {
	allowed := make(map[string]bool, len(fields))
	for _, field := range fields {
		allowed[field] = true
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	open, err := dec.Token()
	if err != nil || open != json.Delim('{') {
		return false
	}
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || !allowed[key] {
			return false
		}
		delete(allowed, key)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil || (key != "retry_after_seconds" && bytes.Equal(value, []byte("null"))) {
			return false
		}
	}
	close, err := dec.Token()
	if err != nil || close != json.Delim('}') || len(allowed) != 0 {
		return false
	}
	_, err = dec.Token()
	return err == io.EOF
}
