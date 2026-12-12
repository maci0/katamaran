package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// lookupFailDiscoverer wraps a Discoverer and fails the pod/node lookups
// with a caller-chosen error, so handleMigrate's 502 path for an upstream
// (non-NotFound) lookup failure can be exercised; a plain stubDiscoverer
// miss wraps orchestrator.ErrPodNotFound/ErrNodeNotFound and takes the 404
// path instead.
type lookupFailDiscoverer struct {
	orchestrator.Discoverer
	podErr  error
	nodeErr error
}

func (d *lookupFailDiscoverer) LookupPodNode(ctx context.Context, namespace, name string) (string, error) {
	if d.podErr != nil {
		return "", d.podErr
	}
	return d.Discoverer.LookupPodNode(ctx, namespace, name)
}

func (d *lookupFailDiscoverer) LookupNodeInternalIP(ctx context.Context, name string) (string, error) {
	if d.nodeErr != nil {
		return "", d.nodeErr
	}
	return d.Discoverer.LookupNodeInternalIP(ctx, name)
}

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
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })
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
// A lookup that proves the pod/node missing is 404 instead; see
// TestMigrateHandler_PodPickerMissingPodIs404.
func TestHandleMigrate_PodLookupFailureIsBadGateway(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		discoverer orchestrator.Discoverer
		wantErr    string
	}{
		{
			name:       "source pod",
			discoverer: &lookupFailDiscoverer{podErr: errors.New("apiserver unavailable")},
			wantErr:    "Source pod lookup failed",
		},
		{
			name: "dest node",
			discoverer: &lookupFailDiscoverer{Discoverer: &stubDiscoverer{pods: []orchestrator.PodInfo{
				{Namespace: "team-a", Name: "web-0", Node: "node1"},
			}}, nodeErr: errors.New("apiserver unavailable")},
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

// TestMigrateHandler_PodPickerMissingPodIs404 pins the 404 distinction:
// a source pod that does not exist is not a malformed request (400) but a
// missing resource, matching the 404 handleAPIFallback gives unknown paths.
func TestMigrateHandler_PodPickerMissingPodIs404(t *testing.T) {
	t.Parallel()
	disc := &stubDiscoverer{nodes: []orchestrator.NodeInfo{{Name: "dst-node", InternalIP: "10.0.0.1"}}}
	app := &App{orch: dummyOrchestrator(t), discoverer: disc}
	form := url.Values{}
	form.Set("source_pod_namespace", "default")
	form.Set("source_pod_name", "missing")
	form.Set("dest_node", "dst-node")
	form.Set("image", "katamaran:dev")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing source pod, got %v: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "missing") {
		t.Fatalf("expected error to name the pod, got %s", w.Body.String())
	}
}

// TestMigrateHandler_PodPickerMissingDestNodeIs404 pins the dest-node side.
func TestMigrateHandler_PodPickerMissingDestNodeIs404(t *testing.T) {
	t.Parallel()
	disc := &stubDiscoverer{pods: []orchestrator.PodInfo{{Namespace: "default", Name: "vm-a", Node: "src-node"}}}
	app := &App{orch: dummyOrchestrator(t), discoverer: disc}
	form := url.Values{}
	form.Set("source_pod_namespace", "default")
	form.Set("source_pod_name", "vm-a")
	form.Set("dest_node", "missing-node")
	form.Set("image", "katamaran:dev")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing dest node, got %v: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "missing-node") {
		t.Fatalf("expected error to name the node, got %s", w.Body.String())
	}
}

// TestHandlePingStart_RepeatedTargetRejected pins that a target given twice
// is rejected rather than answered with whichever value FormValue returns
// first, matching /api/status cursors.
func TestHandlePingStart_RepeatedTargetRejected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		url  string
		body string
	}{
		{"twice in query", "/api/ping?target=192.0.2.1&target=192.0.2.2", ""},
		{"twice in body", "/api/ping", "target=192.0.2.1&target=192.0.2.2"},
		{"split query and body", "/api/ping?target=192.0.2.1", "target=192.0.2.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := &App{}
			req := httptest.NewRequest(http.MethodPost, tc.url, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			w := httptest.NewRecorder()
			app.handlePingStart(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for repeated target, got %v: %s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "target") {
				t.Fatalf("error should name the target, got %s", w.Body.String())
			}
		})
	}
}

// TestHandleMigrateStop_NoRunningMigrationReportsNoID pins the sibling
// contract with /api/ping/stop: when nothing was running, the stop response
// names no running resource. loadgen_type is "" in that case (resetLoadgen
// clears it); migration_id must likewise be "" rather than the ID of the
// last completed migration, which reads as if that migration were the one
// just stopped.
func TestHandleMigrateStop_NoRunningMigrationReportsNoID(t *testing.T) {
	t.Parallel()
	app := &App{}
	app.migrationMutex.Lock()
	app.migrationID = "last-completed"
	app.migrationMutex.Unlock()
	req := httptest.NewRequest(http.MethodPost, "/api/migrate/stop", nil)
	w := httptest.NewRecorder()
	app.handleMigrateStop(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %v (%s)", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v (body=%s)", err, w.Body.String())
	}
	if resp["stopped"] != false {
		t.Fatalf("stopped = %v, want false (nothing was running)", resp["stopped"])
	}
	if resp["migration_id"] != "" {
		t.Fatalf("migration_id = %v, want \"\" when nothing is running", resp["migration_id"])
	}
}

// TestStopEndpoints_UnknownQueryRejected pins that the parameterless stop
// POSTs reject an unknown query parameter like every sibling POST
// (/api/migrate, the loadgen starts), instead of stopping work while
// silently dropping the stray parameter.
func TestStopEndpoints_UnknownQueryRejected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, url string }{
		{"migrate stop unknown", "/api/migrate/stop?bogus=1"},
		{"migrate stop repeated", "/api/migrate/stop?x=1&x=2"},
		{"ping stop unknown", "/api/ping/stop?bogus=1"},
		{"ping stop repeated", "/api/ping/stop?x=1&x=2"},
		{"httpgen stop unknown", "/api/httpgen/stop?bogus=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := &App{}
			req := httptest.NewRequest(http.MethodPost, tc.url, nil)
			w := httptest.NewRecorder()
			app.newMux(false).ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for stray query on %s, got %v (%s)", tc.url, w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "Unknown form field") {
				t.Fatalf("expected error to name the unknown field, got %s", w.Body.String())
			}
		})
	}
}
