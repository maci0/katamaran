package dashboard

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Same Idempotency-Key, different target while running: 422 like
// /api/migrate, not 409.
func TestLoadgenIdempotencyKeyMismatchIs422(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })
	do := func(target, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/ping?target="+target, nil)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		app.handlePingStart(w, req)
		return w
	}
	if w := do("192.0.2.1", "key-1"); w.Code != http.StatusAccepted {
		t.Fatalf("first: code=%d body=%s", w.Code, w.Body.String())
	}
	if w := do("192.0.2.1", "key-1"); w.Code != http.StatusAccepted {
		t.Fatalf("replay same key+target: code=%d body=%s", w.Code, w.Body.String())
	}
	if w := do("192.0.2.2", "key-1"); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("same key different target: code=%d want 422 body=%s", w.Code, w.Body.String())
	}
	if w := do("192.0.2.2", "key-2"); w.Code != http.StatusConflict {
		t.Fatalf("different key different target: code=%d want 409 body=%s", w.Code, w.Body.String())
	}
}

// Invalid tunnel_mode names the form field, not the orchestrator field.
func TestMigrateTunnelModeInvalidNamesField(t *testing.T) {
	t.Parallel()
	app := &App{orch: dummyOrchestrator(t)}
	form := validMigrateForm()
	form.Set("tunnel_mode", "bogus")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "tunnel_mode") {
		t.Fatalf("error must name tunnel_mode, got %s", w.Body.String())
	}
}
