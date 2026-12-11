package dashboard

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// TestHandleReadyzErrorsUseJSONEnvelope pins that every /readyz failure
// branch answers with the shared {"error": ...} JSON envelope (like mgr's
// debug listener and dashboard's own /api handlers) carrying one generic
// "not ready" message, instead of text/plain with a body that always says
// "orchestrator not wired" even when the apiserver is the failing
// dependency. The detailed reason stays in the log only. The 200 body
// stays plain "ok" for kubelet probes.
func TestHandleReadyzErrorsUseJSONEnvelope(t *testing.T) {
	t.Parallel()
	assertErr := func(t *testing.T, w *httptest.ResponseRecorder, wantSubstr string) {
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
		if !strings.Contains(body["error"], wantSubstr) {
			t.Fatalf("error=%q, want substring %q", body["error"], wantSubstr)
		}
	}

	// Within readyzCacheTTL a second probe must not pay a second
	// apiserver round trip; after the TTL it must.
	t.Run("node probe cached within TTL", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		disc := &stubDiscoverer{nodes: []orchestrator.NodeInfo{{Name: "n1"}}}
		app := &App{
			orch:       dummyOrchestrator(t),
			discoverer: disc,
			clock:      func() time.Time { return now },
		}
		probe := func() {
			w := httptest.NewRecorder()
			app.handleReadyz(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("readyz = %d (body=%s), want 200", w.Code, w.Body.String())
			}
		}
		probe()
		probe()
		if disc.nodeExistsCalls != 1 {
			t.Fatalf("NodeExists calls within TTL = %d, want 1", disc.nodeExistsCalls)
		}
		now = now.Add(readyzCacheTTL + time.Second)
		probe()
		if disc.nodeExistsCalls != 2 {
			t.Fatalf("NodeExists calls after TTL = %d, want 2", disc.nodeExistsCalls)
		}
	})

	t.Run("not wired", func(t *testing.T) {
		t.Parallel()
		w := httptest.NewRecorder()
		(&App{}).handleReadyz(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		assertErr(t, w, "not ready")
	})

	t.Run("draining", func(t *testing.T) {
		t.Parallel()
		app := &App{}
		app.draining.Store(true)
		w := httptest.NewRecorder()
		app.handleReadyz(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		assertErr(t, w, "shutting down")
	})

	t.Run("apiserver down uses generic message", func(t *testing.T) {
		t.Parallel()
		app := &App{orch: dummyOrchestrator(t), discoverer: &stubDiscoverer{nodesErr: errors.New("apiserver unreachable")}}
		w := httptest.NewRecorder()
		app.handleReadyz(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		assertErr(t, w, "not ready")
		if strings.Contains(w.Body.String(), "apiserver unreachable") || strings.Contains(w.Body.String(), "not wired") {
			t.Fatalf("apiserver failure must use the generic message without the raw error: %s", w.Body.String())
		}
	})
}
