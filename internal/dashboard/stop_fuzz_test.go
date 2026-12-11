package dashboard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// FuzzHandleStopsAndLists drives arbitrary bodies, query strings, and
// content types through the dashboard endpoints that had no fuzz target:
// POST /api/migrate/stop, POST /api/ping/stop (+ /api/httpgen/stop, same
// handler), GET /api/pods, GET /api/nodes, and GET /api/history. Their
// siblings /api/migrate, /api/status, and the loadgen starts are fuzzed;
// these were not. The integrated surface here is parseFormPOST
// content-type/size gating, unknown/repeated-field rejection on body and
// query (empty allowlists), the namespace-scope filter behind /api/pods,
// the nil-slice-to-[] boundary on /api/nodes and /api/history, and the stop
// handlers' state reads + Orchestrator.Stop reachability.
//
// Invariants: never panics; every response is a decodable JSON object; a 200
// list/history response decodes as an array (never null); a 200 stop carries
// message+stopped and stopped reflects the seeded running state
// (migrate stop: a cancel func was installed; loadgen stop: loadgenRunning);
// a rejected (~400/413/415) stop invokes neither the installed cancel nor
// Orchestrator.Stop and leaves the running state untouched; /api/pods never
// discloses a pod outside the namespace scope. GET handlers take no body or
// parameters the UI sends, so query fuzzing concentrates there; body/query
// fuzzing concentrates on the POST stops.
func FuzzHandleStopsAndLists(f *testing.F) {
	seeds := []struct{ body, rawQuery, contentType string }{
		{"", "", "application/x-www-form-urlencoded"},
		{"", "", ""},
		{"x=1", "", "application/x-www-form-urlencoded"},
		{"", "x=1", "application/x-www-form-urlencoded"},
		{"", "x=1&x=2", "application/x-www-form-urlencoded"},
		{"target=192.0.2.1", "", "application/x-www-form-urlencoded"},
		{"", "", "application/json"},
		{"a=b=c", "", "application/x-www-form-urlencoded"},
		{"%zz", "", "application/x-www-form-urlencoded"},
		{"", "%zz=1", "application/x-www-form-urlencoded"},
		{"", "logs_after=1", "application/x-www-form-urlencoded"},
		{"", "", "application/x-www-form-urlencoded; charset=utf-8"},
		{strings.Repeat("a", 8192), "", "application/x-www-form-urlencoded"},
		{"x=1&x=2", "", "application/x-www-form-urlencoded"},
	}
	for _, s := range seeds {
		f.Add(s.body, s.rawQuery, s.contentType)
	}

	f.Fuzz(func(t *testing.T, body, rawQuery, contentType string) {
		scope, err := newNamespaceScope("default", true)
		if err != nil {
			t.Fatal(err)
		}
		newApp := func() (*App, *fakeOrchestrator, *bool) {
			orch := newFakeOrchestrator("success")
			// Seed a run the fake knows, so handleMigrateStop's
			// Orchestrator.Stop reaches a real run when accepted.
			id, aerr := orch.Apply(t.Context(), orchestrator.Request{
				SourceNode: "n1", DestNode: "n2", DestIP: "10.0.0.20",
				Image: "katamaran:dev", SourceQMP: "/q.sock", VMIP: "10.0.0.9",
			})
			if aerr != nil {
				t.Fatal(aerr)
			}
			cancelled := false
			_, cancel := context.WithCancel(context.Background())
			app := &App{
				namespaces:      scope,
				orch:            orch,
				orchMigrationID: id,
				migrationID:     "seed-migration",
				migrationCancel: func() { cancelled = true; cancel() },
				discoverer: &stubDiscoverer{
					pods: []orchestrator.PodInfo{
						{Namespace: "default", Name: "vm-a", Node: "n1"},
						{Namespace: "other", Name: "vm-b", Node: "n2"},
						{Namespace: "default", Name: "vm-c", Node: "n2", PodIP: "10.0.0.9"},
					},
					nodes: []orchestrator.NodeInfo{{Name: "n1", InternalIP: "10.0.0.1"}},
				},
			}
			app.migrationHistory = []MigrationHistoryEntry{{MigrationID: "m1", Result: "success"}}
			app.loadgenRunning = true
			app.loadgenType = "ping"
			return app, orch, &cancelled
		}
		post := func(app *App, path string, h func(*App, http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.URL.RawQuery = rawQuery
			if contentType != "" {
				req.Header.Set("Content-Type", contentType)
			}
			rr := httptest.NewRecorder()
			h(app, rr, req)
			return rr
		}
		get := func(app *App, path string, h func(*App, http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.URL.RawQuery = rawQuery
			rr := httptest.NewRecorder()
			h(app, rr, req)
			return rr
		}
		assertJSONObj := func(name string, rr *httptest.ResponseRecorder) {
			// Errors and stop acks are objects; list/history 200s are arrays.
			var probe any
			if err := json.Unmarshal(rr.Body.Bytes(), &probe); err != nil {
				t.Fatalf("%s status %d: response not JSON (%v): %q", name, rr.Code, err, rr.Body.String())
			}
			if rr.Code != http.StatusOK {
				if _, ok := probe.(map[string]any); !ok {
					t.Fatalf("%s status %d: error response not a JSON object: %q", name, rr.Code, rr.Body.String())
				}
			}
		}

		// --- POST stops (fresh app per handler: an accepted stop mutates) ---
		for _, tc := range []struct {
			name string
			path string
			h    func(*App, http.ResponseWriter, *http.Request)
		}{
			{"migrate/stop", "/api/migrate/stop", (*App).handleMigrateStop},
			{"ping/stop", "/api/ping/stop", (*App).handleLoadgenStop},
		} {
			app, orch, cancelled := newApp()
			rr := post(app, tc.path, tc.h)
			assertJSONObj(tc.name, rr)
			if rr.Code == http.StatusOK {
				var resp struct {
					Message string `json:"message"`
					Stopped bool   `json:"stopped"`
				}
				if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
					t.Fatalf("%s 200 does not decode: %v", tc.name, err)
				}
				if !resp.Stopped {
					t.Fatalf("%s 200 stopped=false but a run was seeded: %q", tc.name, rr.Body.String())
				}
				if tc.name == "migrate/stop" {
					if !*cancelled {
						t.Fatalf("migrate/stop 200 but installed cancel never invoked")
					}
					if orch.StopCalls() == 0 {
						t.Fatalf("migrate/stop 200 but Orchestrator.Stop never called")
					}
				}
				continue
			}
			// Rejected: no side effect may have fired.
			if *cancelled {
				t.Fatalf("%s status %d rejection but migration cancel invoked", tc.name, rr.Code)
			}
			if orch.StopCalls() != 0 {
				t.Fatalf("%s status %d rejection but Orchestrator.Stop called %d times", tc.name, rr.Code, orch.StopCalls())
			}
			app.loadgenMutex.Lock()
			stillRunning := app.loadgenRunning
			app.loadgenMutex.Unlock()
			if tc.name == "ping/stop" && !stillRunning {
				t.Fatalf("%s status %d rejection but loadgen slot was cleared", tc.name, rr.Code)
			}
		}

		// --- GET lists/history (one app; reads do not mutate running state) ---
		app, _, _ := newApp()
		for _, tc := range []struct {
			name string
			path string
			h    func(*App, http.ResponseWriter, *http.Request)
			// nonNullKey, when set, names the array a 200 must carry.
			check func(t *testing.T, rr *httptest.ResponseRecorder)
		}{
			{"pods", "/api/pods", (*App).handleListPods, func(t *testing.T, rr *httptest.ResponseRecorder) {
				var pods []orchestrator.PodInfo
				if err := json.Unmarshal(rr.Body.Bytes(), &pods); err != nil {
					t.Fatalf("pods 200 not an array (%v): %q", err, rr.Body.String())
				}
				if pods == nil {
					t.Fatalf("pods 200 is JSON null: %q", rr.Body.String())
				}
				for _, p := range pods {
					if !scope.allows(p.Namespace) {
						t.Fatalf("pods discloses out-of-scope namespace %q: %+v", p.Namespace, pods)
					}
				}
			}},
			{"nodes", "/api/nodes", (*App).handleListNodes, func(t *testing.T, rr *httptest.ResponseRecorder) {
				var nodes []orchestrator.NodeInfo
				if err := json.Unmarshal(rr.Body.Bytes(), &nodes); err != nil {
					t.Fatalf("nodes 200 not an array (%v): %q", err, rr.Body.String())
				}
				if nodes == nil {
					t.Fatalf("nodes 200 is JSON null: %q", rr.Body.String())
				}
			}},
			{"history", "/api/history", (*App).handleHistory, func(t *testing.T, rr *httptest.ResponseRecorder) {
				var hist []MigrationHistoryEntry
				if err := json.Unmarshal(rr.Body.Bytes(), &hist); err != nil {
					t.Fatalf("history 200 not an array (%v): %q", err, rr.Body.String())
				}
				if hist == nil {
					t.Fatalf("history 200 is JSON null: %q", rr.Body.String())
				}
				if len(hist) != 1 || hist[0].MigrationID != "m1" {
					t.Fatalf("history = %+v, want the seeded m1 entry", hist)
				}
			}},
		} {
			rr := get(app, tc.path, tc.h)
			assertJSONObj(tc.name, rr)
			if rr.Code == http.StatusOK {
				tc.check(t, rr)
			} else if rr.Code != http.StatusBadRequest {
				t.Fatalf("%s status %d, want 200 or 400: %q", tc.name, rr.Code, rr.Body.String())
			}
		}
	})
}
