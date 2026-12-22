package shopapi

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

const opsPath = "/ops/reconciliations"

// OpsTrigger registers a manual run or joins the active run. The caller's
// context bounds registration. The coordinator owns the lifetime of the run.
type OpsTrigger interface {
	Trigger(ctx context.Context) (runID string, joined bool, err error)
}

// RegisterOps adds the diagnostic routes to the shop mux.
func RegisterOps(mux *http.ServeMux, db *sql.DB, trigger OpsTrigger, token string) {
	dispatch := func(handle http.HandlerFunc, methods ...string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !slices.Contains(methods, r.Method) {
				w.Header().Set("Allow", strings.Join(methods, ", "))
				writeError(w, 405, "method_not_allowed")
				return
			}
			tokens := r.Header.Values("X-Demo-Token")
			if token == "" || len(tokens) != 1 ||
				subtle.ConstantTimeCompare([]byte(tokens[0]), []byte(token)) != 1 {
				writeError(w, 401, "unauthorized")
				return
			}
			if r.URL.RawQuery != "" {
				writeError(w, 400, "invalid_request")
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			handle(w, r.WithContext(ctx))
		}
	}
	mux.HandleFunc(opsPath, dispatch(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			triggerOps(w, r, trigger)
			return
		}
		writeOpsRuns(w, r, db, "")
	}, http.MethodGet, http.MethodHead, http.MethodPost))
	mux.HandleFunc(opsPath+"/{id}", dispatch(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !uuidV4.MatchString(id) {
			writeError(w, 404, "not_found")
			return
		}
		writeOpsRuns(w, r, db, id)
	}, http.MethodGet, http.MethodHead))
	for _, path := range []string{"/ops", "/ops/"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, 404, "not_found")
		})
	}
}

func triggerOps(w http.ResponseWriter, r *http.Request, trigger OpsTrigger) {
	if !isJSON(r) {
		writeError(w, 415, "unsupported_media_type")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if _, ok := objectFields(body); err != nil || !ok {
		writeError(w, 400, "invalid_request")
		return
	}
	runID, joined, err := trigger.Trigger(r.Context())
	if err != nil || !uuidV4.MatchString(runID) {
		writeError(w, 503, "temporarily_unavailable")
		return
	}
	w.Header().Set("Location", opsPath+"/"+runID)
	writeJSON(w, 202, struct {
		RunID  string `json:"run_id"`
		Joined bool   `json:"joined"`
	}{runID, joined})
}

func writeOpsRuns(w http.ResponseWriter, r *http.Request, db *sql.DB, id string) {
	runs, err := readOpsRuns(r.Context(), db, id)
	switch {
	case err != nil:
		writeError(w, 503, "temporarily_unavailable")
	case id == "":
		writeJSON(w, 200, struct {
			Runs []opsRun `json:"runs"`
		}{runs})
	case len(runs) == 0:
		writeError(w, 404, "not_found")
	default:
		writeJSON(w, 200, runs[0])
	}
}
