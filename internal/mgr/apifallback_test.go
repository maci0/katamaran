package mgr

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maci0/katamaran/internal/controller"
)

// TestDebugMux_UnknownAndWrongMethodJSON pins the error envelope on the
// debug listener: unknown path is a JSON 404, a known path under the wrong
// method is a JSON 405 with Allow, matching the dashboard API fallback
// instead of net/http's text/plain bodies.
func TestDebugMux_UnknownAndWrongMethodJSON(t *testing.T) {
	t.Parallel()
	mux := DebugMux(context.Background(), false, nil)
	cases := []struct {
		method, path, allow string
		code                int
	}{
		{http.MethodGet, "/nope", "", http.StatusNotFound},
		{http.MethodPost, "/healthz", "GET, HEAD", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/metrics", "GET, HEAD", http.StatusMethodNotAllowed},
		{http.MethodPost, "/debug/vars", "", http.StatusNotFound},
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
}

// TestWebhookMux_UnknownAndWrongMethodJSON pins the same envelope on the
// admission webhook listener.
func TestWebhookMux_UnknownAndWrongMethodJSON(t *testing.T) {
	t.Parallel()
	mux := webhookMux(&controller.Reconciler{})
	cases := []struct {
		method, path, allow string
		code                int
	}{
		{http.MethodGet, "/nope", "", http.StatusNotFound},
		{http.MethodGet, "/admit", "POST", http.StatusMethodNotAllowed},
		{http.MethodPost, "/healthz", "GET, HEAD", http.StatusMethodNotAllowed},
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
}
