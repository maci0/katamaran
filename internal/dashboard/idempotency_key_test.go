package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A retry of one logical /api/migrate submission (the 202 response was
// lost, the operator resends) carries the same Idempotency-Key and must
// replay the first migration's 202 instead of starting a second VM
// migration -- including after the first has finished, when the plain
// isMigrating guard no longer applies. The same key with a different
// request is a client bug and must be rejected, not silently replayed.
func migrateReqWithKey(formBody, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(formBody))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	return w
}

func doMigrateKey(t *testing.T, app *App, formBody, key string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(formBody))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	var body map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w, body["migration_id"]
}

func startedCount(app *App) int64 {
	app.migrationMutex.Lock()
	defer app.migrationMutex.Unlock()
	return app.migrationsStarted
}

func TestHandleMigrate_IdempotencyKeyReplayAfterFinish(t *testing.T) {
	t.Parallel()
	app := &App{orch: dummyOrchestrator(t)}
	form := validMigrateForm().Encode()

	w1, id1 := doMigrateKey(t, app, form, "retry-key-1")
	if w1.Code != http.StatusAccepted || id1 == "" {
		t.Fatalf("first submission: status=%d id=%q, want 202 with id", w1.Code, id1)
	}
	waitMigrationDone(t, app, 5*1000*1000*1000)

	// Retry after completion: same key, same request -> replay, no restart.
	w2, id2 := doMigrateKey(t, app, form, "retry-key-1")
	if w2.Code != http.StatusAccepted {
		t.Fatalf("retry submission: status=%d, want 202 replay (body=%s)", w2.Code, w2.Body.String())
	}
	if id2 != id1 {
		t.Fatalf("retry submission id=%q, want first id %q", id2, id1)
	}
	if got := startedCount(app); got != 1 {
		t.Fatalf("migrationsStarted=%d, want 1 (retry must not re-migrate)", got)
	}
}

func TestHandleMigrate_IdempotencyKeyMismatchRejected(t *testing.T) {
	t.Parallel()
	app := &App{orch: dummyOrchestrator(t)}
	form := validMigrateForm()
	w1, _ := doMigrateKey(t, app, form.Encode(), "retry-key-2")
	if w1.Code != http.StatusAccepted {
		t.Fatalf("first submission: status=%d, want 202", w1.Code)
	}
	waitMigrationDone(t, app, 5*1000*1000*1000)

	form2 := validMigrateForm()
	form2.Set("dest_ip", "192.0.2.99")
	w2, _ := doMigrateKey(t, app, form2.Encode(), "retry-key-2")
	if w2.Code != http.StatusUnprocessableEntity {
		t.Fatalf("key reuse with different request: status=%d, want 422 (body=%s)", w2.Code, w2.Body.String())
	}
	if got := startedCount(app); got != 1 {
		t.Fatalf("migrationsStarted=%d, want 1", got)
	}
}

func TestHandleMigrate_InvalidIdempotencyKeyRejected(t *testing.T) {
	t.Parallel()
	app := &App{orch: dummyOrchestrator(t)}
	form := validMigrateForm().Encode()
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Idempotency-Key", "bad key with spaces")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid key: status=%d, want 400 (body=%s)", w.Code, w.Body.String())
	}
	if got := startedCount(app); got != 0 {
		t.Fatalf("migrationsStarted=%d, want 0", got)
	}
}
