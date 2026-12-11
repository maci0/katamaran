package mgr

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestDebugReadyzErrorsUseJSONEnvelope pins that both /readyz failure
// branches (draining, dependency down) answer with the shared
// {"error": ...} JSON envelope like every other mgr error (mux fallback,
// webhook), instead of net/http's text/plain http.Error body. The 200
// bodies stay plain "ok"/"ready" for kubelet probes; only the error
// shape changes.
func TestDebugReadyzErrorsUseJSONEnvelope(t *testing.T) {
	t.Parallel()
	assertJSONError := func(t *testing.T, w *httptest.ResponseRecorder, want string) {
		t.Helper()
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status=%d, want 503 (body=%s)", w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type=%q, want application/json (body=%s)", ct, w.Body.String())
		}
		if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control=%q, want no-store", cc)
		}
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("body is not the JSON error envelope: %v (body=%s)", err, w.Body.String())
		}
		if body["error"] != want {
			t.Fatalf("error=%q, want %q", body["error"], want)
		}
	}

	t.Run("draining", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		mux := DebugMux(ctx, false, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		assertJSONError(t, w, "shutting down")
	})

	t.Run("dependency down", func(t *testing.T) {
		t.Parallel()
		mux := DebugMux(context.Background(), false, func(context.Context) error {
			return errors.New("apiserver unreachable")
		})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		assertJSONError(t, w, "dependency unavailable")
	})
}
