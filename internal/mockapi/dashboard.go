package mockapi

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"maddevs.test/payments/internal/operator"
)

var idPrefix = regexp.MustCompile(`^[a-f0-9-]{0,36}$`)

func (a *api) dashboard(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["page"]) > 1 || len(q["q"]) > 1 || !idPrefix.MatchString(q.Get("q")) {
		writeError(w, 400, "invalid_request")
		return
	}
	for name := range q {
		if name != "page" && name != "q" {
			writeError(w, 400, "invalid_request")
			return
		}
	}
	var page int
	if q.Has("page") {
		page, err = strconv.Atoi(q.Get("page"))
		if err != nil || page < 0 || page > 100000 {
			writeError(w, 400, "invalid_request")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	list, err := a.service.Dashboard(ctx, page, q.Get("q"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	more := len(list) > operator.PageSize
	if more {
		list = list[:operator.PageSize]
	}
	a.faults.mu.Lock()
	profile := *a.faults.profile
	a.faults.mu.Unlock()
	writeJSON(w, 200, struct {
		Payments []operator.DashboardPayment `json:"payments"`
		HasMore  bool                        `json:"has_more"`
		Faults   faultProfile                `json:"faults"`
	}{list, more, profile})
}
