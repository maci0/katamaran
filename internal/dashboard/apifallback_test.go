package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestMux_NonAPIUnknownAndWrongMethodJSON pins that unmatched non-API
// paths answer with the same JSON error envelope as /api (405 + Allow for
// a registered path under the wrong method, 404 otherwise) instead of
// net/http's text/plain bodies, while registered routes still serve.
func TestMux_NonAPIUnknownAndWrongMethodJSON(t *testing.T) {
	t.Parallel()
	app := &App{}
	mux := app.newMux(false)
	cases := []struct {
		method, path, allow string
		code                int
	}{
		{http.MethodGet, "/nope", "", http.StatusNotFound},
		{http.MethodPost, "/healthz", "GET, HEAD", http.StatusMethodNotAllowed},
		{http.MethodPost, "/", "GET, HEAD", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/assets/chart-4.5.1.min.js", "GET, HEAD", http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.code {
			t.Fatalf("%s %s: status=%d, want %d (body=%s)", tc.method, tc.path, w.Code, tc.code, w.Body.String())
		}
		if got := w.Header().Get("Allow"); got != tc.allow {
			t.Fatalf("%s %s: Allow=%q, want %q", tc.method, tc.path, got, tc.allow)
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("%s %s: Content-Type=%q, want application/json", tc.method, tc.path, ct)
		}
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["error"] == "" {
			t.Fatalf("%s %s: body=%q, want JSON error envelope", tc.method, tc.path, w.Body.String())
		}
	}
	// Registered routes keep precedence over the catch-all.
	for _, path := range []string{"/healthz", "/"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d, want 200 (catch-all shadowed a route)", path, w.Code)
		}
	}
}
