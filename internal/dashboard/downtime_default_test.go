package dashboard

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/migcontract"
)

// TestHandleMigrate_OmittedDowntimeUsesSharedDefault pins the dashboard
// omission path: a form with no downtime field must reach the orchestrator
// with migcontract.DefaultDowntimeMS, not 0 (which native_jobs drops, so
// QEMU would run with no downtime bound while every other entry point
// defaults 25ms). Mirrors the multifd omission default in
// formToOrchestratorRequest.
func TestHandleMigrate_OmittedDowntimeUsesSharedDefault(t *testing.T) {
	t.Parallel()
	orch := newFakeOrchestrator("success")
	app := &App{orch: orch}
	form := validMigrateForm() // no downtime field
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("omitted downtime: got status %d, want 202; body: %s", w.Code, w.Body.String())
	}
	waitMigrationDone(t, app, 5*time.Second)
	if got := orch.LastRequest().DowntimeMS; got != migcontract.DefaultDowntimeMS {
		t.Fatalf("omitted downtime reached orchestrator as %dms, want shared default %dms", got, migcontract.DefaultDowntimeMS)
	}
}
