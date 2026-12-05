package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTargets(t *testing.T) {
	named := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(name)) })
	}
	h := Targets(map[string]http.Handler{"orders": named("orders"), "billing": named("billing")})

	for _, tc := range []struct {
		url    string
		status int
		body   string
	}{
		{"/api/v1/queries?target=orders", 200, "orders"},
		{"/api/v1/report?target=billing&format=markdown", 200, "billing"},
		{"/api/v1/queries", 400, "target is required: one of billing, orders"},
		{"/api/v1/queries?target=nope", 404, "unknown target nope"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", tc.url, nil))
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.body) {
			t.Errorf("%s: %d %q, want %d containing %q", tc.url, rec.Code, rec.Body.String(), tc.status, tc.body)
		}
	}
}
