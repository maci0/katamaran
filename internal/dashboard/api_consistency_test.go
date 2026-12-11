package dashboard

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// TestHandleMigrate_RepeatedFieldRejected pins that a form field sent twice
// is rejected naming the field, the same contract /api/status gives a
// repeated cursor. PostFormValue returns the first value, so the second
// dest_node would otherwise be silently discarded.
func TestHandleMigrate_RepeatedFieldRejected(t *testing.T) {
	t.Parallel()
	app := &App{}
	form := validMigrateForm()
	body := form.Encode() + "&dest_node=node3"
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a repeated field, got %v (%s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "dest_node") {
		t.Fatalf("expected response to name the repeated field, got %s", w.Body.String())
	}
}

// TestHandleLoadgenStart_TargetInQueryAndBodyRejected pins that a target
// supplied in both transports is rejected: r.Form merges the two into one
// field with two values, and FormValue would silently apply the first.
func TestHandleLoadgenStart_TargetInQueryAndBodyRejected(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(app.stopLoadgen)
	req := httptest.NewRequest(http.MethodPost, "/api/ping?target=192.0.2.1", strings.NewReader("target=192.0.2.2"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handlePingStart(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a target in both query and body, got %v (%s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "target") {
		t.Fatalf("expected response to name the repeated field, got %s", w.Body.String())
	}
}

// TestHandleMigrate_PodLookupFailureIsBadGateway pins that an apiserver
// lookup behind a well-formed form answers 502, matching the list
// endpoints' upstream-failure status, rather than 400 (a client mistake).
func TestHandleMigrate_PodLookupFailureIsBadGateway(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		discoverer *stubDiscoverer
		wantErr    string
	}{
		{
			name:       "source pod",
			discoverer: &stubDiscoverer{},
			wantErr:    "Source pod lookup failed",
		},
		{
			name: "dest node",
			discoverer: &stubDiscoverer{pods: []orchestrator.PodInfo{
				{Namespace: "team-a", Name: "web-0", Node: "node1"},
			}},
			wantErr: "Destination node lookup failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := &App{discoverer: tc.discoverer}
			req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(podModeForm("team-a", "web-0").Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			app.handleMigrate(w, req)
			if w.Code != http.StatusBadGateway {
				t.Fatalf("expected 502 for an upstream lookup failure, got %v (%s)", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.wantErr) {
				t.Fatalf("expected response %q, got %s", tc.wantErr, w.Body.String())
			}
		})
	}
}
