package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestHandleMigrate_InvalidDowntimeNamesField pins the shared validation
// envelope on /api/migrate: every sibling invalid-value error names its
// field ("Invalid value for <field> ..."), so downtime must too, rather
// than a bare "Invalid downtime value" a generic client cannot attribute.
func TestHandleMigrate_InvalidDowntimeNamesField(t *testing.T) {
	t.Parallel()
	app := &App{}
	form := validMigrateForm()
	form.Set("downtime", "0")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for downtime=0, got %v (%s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Invalid value for downtime") {
		t.Fatalf("expected error to name the field, got %s", w.Body.String())
	}
}

// TestLoadgenStarts_SiblingTargetEcho pins that /api/ping and /api/httpgen
// both echo the validated target in the same field: ping reports the
// resolved IP literal it dials (an accepted host:port input losing its
// non-connectable port is pinned separately), httpgen reports the target
// verbatim (its dialer re-screens every resolution, so it is not pinned
// to one checked IP the way ping is). An IP target at httpgen must come
// back verbatim, not dropped or rewritten.
func TestLoadgenStarts_SiblingTargetEcho(t *testing.T) {
	t.Parallel()
	t.Run("httpgen ip", func(t *testing.T) {
		t.Parallel()
		app := &App{}
		t.Cleanup(func() { stopLoadgenAndWait(t, app) })
		req := httptest.NewRequest(http.MethodPost, "/api/httpgen?target=192.0.2.1", nil)
		w := httptest.NewRecorder()
		app.handleHTTPStart(w, req)
		if w.Code != http.StatusAccepted {
			t.Fatalf("expected 202, got %v (%s)", w.Code, w.Body.String())
		}
		var resp map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v (body=%s)", err, w.Body.String())
		}
		if resp["target"] != "192.0.2.1" {
			t.Fatalf("target = %q, want %q (verbatim caller target)", resp["target"], "192.0.2.1")
		}
	})
}
