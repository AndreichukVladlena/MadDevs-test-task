package shopapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const opsTestToken = "diagnostic-test-token"
const opsTestRun = "faaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

type opsTriggerFunc func(context.Context) (string, bool, error)

func (f opsTriggerFunc) Trigger(ctx context.Context) (string, bool, error) { return f(ctx) }

func opsRequest(mux http.Handler, method, path, body string, tokens ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for _, token := range tokens {
		r.Header.Add("X-Demo-Token", token)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func TestOpsRoutes(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux, nil, nil, Config{OwnerID: testOwner, BuyerToken: testToken})
	calls := 0
	RegisterOps(mux, nil, opsTriggerFunc(func(ctx context.Context) (string, bool, error) {
		calls++
		switch calls {
		case 1, 2:
			return opsTestRun, calls == 2, nil
		default:
			return "", false, errors.New("internal coordinator error")
		}
	}), opsTestToken)
	for _, token := range []string{"", testToken, "unknown"} {
		for _, path := range []string{opsPath, opsPath + "/" + opsTestRun} {
			expectError(t, opsRequest(mux, "GET", path, "", token), 401, "unauthorized")
		}
		expectError(t, opsRequest(mux, "POST", opsPath, "{}", token), 401, "unauthorized")
	}
	expectError(t, opsRequest(mux, "GET", opsPath, "", opsTestToken, opsTestToken), 401, "unauthorized")
	expectError(t, opsRequest(mux, "GET", "/api/me", "", opsTestToken), 401, "unauthorized")
	expectError(t, opsRequest(mux, "GET", "/ops/unknown", "", opsTestToken), 404, "not_found")
	expectError(t, opsRequest(mux, "GET", opsPath+"/invalid", "", opsTestToken), 404, "not_found")
	for _, tc := range []struct{ method, path, allow string }{
		{"DELETE", opsPath, "GET, HEAD, POST"},
		{"POST", opsPath + "/" + opsTestRun, "GET, HEAD"},
	} {
		w := opsRequest(mux, tc.method, tc.path, "{}", opsTestToken)
		expectError(t, w, 405, "method_not_allowed")
		if w.Header().Get("Allow") != tc.allow {
			t.Fatalf("Allow = %q", w.Header().Get("Allow"))
		}
	}
	for _, body := range []string{"", "null", "[]", "{}{}", `{"unexpected":true}`, "{", strings.Repeat(" ", maxBodyBytes) + "{}"} {
		expectError(t, opsRequest(mux, "POST", opsPath, body, opsTestToken), 400, "invalid_request")
	}
	expectError(t, opsRequest(mux, "POST", opsPath+"?owner=another", "{}", opsTestToken), 400, "invalid_request")
	r := httptest.NewRequest("POST", opsPath, strings.NewReader("{}"))
	r.Header.Set("X-Demo-Token", opsTestToken)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	expectError(t, w, 415, "unsupported_media_type")
	if calls != 0 {
		t.Fatalf("invalid requests triggered %d runs", calls)
	}

	for _, joined := range []bool{false, true} {
		w := opsRequest(mux, "POST", opsPath, "{ }", opsTestToken)
		want := fmt.Sprintf(`{"run_id":%q,"joined":%t}`, opsTestRun, joined)
		if w.Code != 202 || w.Header().Get("Location") != opsPath+"/"+opsTestRun ||
			w.Header().Get("Content-Type") != "application/json" || strings.TrimSpace(w.Body.String()) != want {
			t.Fatalf("unexpected trigger response: HTTP %d %v %s", w.Code, w.Header(), w.Body)
		}
	}
	w = opsRequest(mux, "POST", opsPath, "{}", opsTestToken)
	expectError(t, w, 503, "temporarily_unavailable")
	if calls != 3 || w.Header().Get("Location") != "" {
		t.Fatalf("unexpected trigger failure: %d calls, headers %v", calls, w.Header())
	}
}

func TestOpsWithoutToken(t *testing.T) {
	mux := http.NewServeMux()
	RegisterOps(mux, nil, nil, "")
	expectError(t, opsRequest(mux, "POST", opsPath, "{}", ""), 401, "unauthorized")
	expectError(t, opsRequest(mux, "GET", opsPath, "", opsTestToken), 401, "unauthorized")
}
