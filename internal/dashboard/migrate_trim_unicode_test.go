package dashboard

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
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
			form.Set("qmp_source", padding+"/run/qmp.sock"+padding)
			form.Set("qmp_dest", padding+"/run/qmp-dest.sock"+padding)
			form.Set("tap", padding+"tap0"+padding)
			form.Set("tap_netns", padding+"/run/netns"+padding)
			form.Set("image", padding+"katamaran:dev"+padding)
			form.Set("downtime", padding+"200"+padding)
			form.Set("tunnel_mode", padding+"ipip"+padding)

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
			if got.SourceQMP != "/run/qmp.sock" || got.DestQMP != "/run/qmp-dest.sock" || got.TapIface != "tap0" || got.TapNetns != "/run/netns" || got.Image != "katamaran:dev" {
				t.Fatalf("Request = %+v, want trimmed qmp/tap/image", got)
			}
		})
	}
}
