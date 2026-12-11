package dashboard

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// The dashboard JS validates trimmed field values (value.trim()) but
// submits the raw field contents. A pasted dest_node padded with ASCII
// spaces or a Unicode space (NBSP) therefore passed client validation
// and then failed the server gate ("Invalid value for dest_node").
// Ingestion must trim the same whitespace the UI trims so the two
// agree; the stored Request carries the unpadded identity.
func TestHandleMigrate_TrimsPaddedIdentityFields(t *testing.T) {
	for _, padding := range []string{" ", "\u00a0", "\t"} {
		t.Run("padding_"+padding, func(t *testing.T) {
			fake := dummyOrchestrator(t)
			app := &App{orch: fake}
			t.Cleanup(func() {
				app.migrationMutex.Lock()
				if app.migrationCancel != nil {
					app.migrationCancel()
				}
				app.migrationMutex.Unlock()
			})
			form := url.Values{}
			form.Set("source_node", padding+"worker-a"+padding)
			form.Set("dest_node", padding+"worker-b"+padding)
			form.Set("dest_ip", "10.0.0.20")
			form.Set("vm_ip", "10.0.0.5")
			form.Set("qmp_source", "/run/qmp.sock")
			form.Set("qmp_dest", "/run/qmp-dest.sock")
			form.Set("tap", "tap0")
			form.Set("image", "katamaran:dev")

			req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			app.handleMigrate(w, req)
			if w.Code != http.StatusAccepted {
				t.Fatalf("expected 202 for padded identity fields, got %v: %s", w.Code, w.Body.String())
			}
			waitMigrationDone(t, app, 5*time.Second)
			got := fake.LastRequest()
			if got.SourceNode != "worker-a" || got.DestNode != "worker-b" {
				t.Fatalf("Request nodes = %q/%q, want worker-a/worker-b (trimmed)", got.SourceNode, got.DestNode)
			}
			_ = orchestrator.SameNode
		})
	}
}
