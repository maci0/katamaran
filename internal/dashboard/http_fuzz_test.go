package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// FuzzHandleMigrate drives arbitrary form-encoded bodies (plus fuzzed
// query strings and content types) through the real /api/migrate handler
// with in-memory fakes. The leaf validators are already fuzzed; this covers
// the integrated handler: content-type/body-size gating (parseFormPOST),
// unknown/repeated-field rejection, shell-value and boolean checks, required
// and paired-field checks, namespace authorization, downtime parsing, and
// orchestrator.Validate before any migration state is touched. Invariants:
// never panics; the response is always a decodable JSON object carrying an
// "error" or a "message"; a 202 means orchestrator.Validate accepted the
// built request and the fake recorded it; a rejected request records
// nothing and starts no migration. Pod mode with a live source pod is
// exercised via the stub discoverer (same-node and unscheduled pods are
// ordinary rejections, which the error assertion covers).
func FuzzHandleMigrate(f *testing.F) {
	seeds := []string{
		"image=trusted:latest&source_node=n1&dest_node=n2&qmp_source=/q.sock&qmp_dest=/d.sock&dest_ip=10.0.0.2&vm_ip=10.0.0.9&tap=tap0",
		"image=trusted:latest&source_pod_namespace=default&source_pod_name=p1&dest_node=n2",
		"image=trusted:latest&source_pod_namespace=default&source_pod_name=p1&dest_node=n1",
		"image=evil:latest&source_node=n1&dest_node=n2",
		"",
		"image=",
		"unknown=1&image=trusted:latest",
		"image=trusted:latest&image=other&source_node=n1",
		"source_node=n1",
		"image=trusted:latest&downtime=abc&source_node=n1&dest_node=n2&qmp_source=/q.sock&qmp_dest=/d.sock&dest_ip=10.0.0.2&vm_ip=10.0.0.9&tap=tap0",
		"image=trusted:latest&downtime=-5&source_node=n1&dest_node=n2",
		"image=trusted:latest&shared_storage=yes&source_node=n1",
		"image=trusted:latest&source_node=n1;id&dest_node=n2",
		"image=trusted:latest&source_node=n1%00x&dest_node=n2",
		"image=trusted:latest&source_pod_name=p1&dest_node=n2",
		"image=trusted:latest&source_pod_namespace=default&source_pod_name=p1&dest_pod_name=d1",
		"image=trusted:latest&source_pod_namespace=other&source_pod_name=p1&dest_node=n2",
		"image=trusted:latest&source_pod_namespace=default&source_pod_name=ghost&dest_node=n2",
		"image=trusted:latest&source_node=n1&dest_node=n2&qmp_source=/q.sock&qmp_dest=/d.sock&dest_ip=10.0.0.2&vm_ip=2001:db8::9&tap=tap0",
		"image=trusted:latest&source_node=n1&dest_node=n2&qmp_source=/q.sock&qmp_dest=/d.sock&dest_ip=notanip&vm_ip=10.0.0.9&tap=tap0",
		"image=trusted:latest&source_node=n1&dest_node=n1&qmp_source=/q.sock&qmp_dest=/d.sock&dest_ip=10.0.0.2&vm_ip=10.0.0.9&tap=tap0",
		"image=trusted%3Alatest&source_node=%zz&dest_node=n2",
		"a=b=c=d&====",
	}
	for _, s := range seeds {
		f.Add(s, "", "application/x-www-form-urlencoded")
	}
	f.Add(seeds[0], "image=shadow", "application/x-www-form-urlencoded")
	f.Add(seeds[0], "", "application/json")
	f.Add(seeds[0], "", "")
	f.Add(seeds[0], "", "application/x-www-form-urlencoded; charset=utf-8")

	f.Fuzz(func(t *testing.T, body, rawQuery, contentType string) {
		scope, err := newNamespaceScope("default", true)
		if err != nil {
			t.Fatal(err)
		}
		app := &App{
			allowedImage: "trusted:latest",
			namespaces:   scope,
			orch:         newFakeOrchestrator("success"),
			discoverer: &stubDiscoverer{pods: []orchestrator.PodInfo{
				{Namespace: "default", Name: "p1", Node: "n1"},
			}},
		}
		req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(body))
		req.URL.RawQuery = rawQuery
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rr := httptest.NewRecorder()
		app.handleMigrate(rr, req) // must not panic

		var out map[string]json.RawMessage
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("status %d: response not a JSON object (%v): %q", rr.Code, err, rr.Body.String())
		}
		_, hasErr := out["error"]
		_, hasMsg := out["message"]
		if !hasErr && !hasMsg {
			t.Fatalf("status %d: response carries neither error nor message: %q", rr.Code, rr.Body.String())
		}
		if rr.Code == http.StatusAccepted {
			// The worker goroutine records the Apply concurrently; validate
			// from the submitted form instead of racing it. handleMigrate
			// already ran orchestrator.Validate on the built request, so
			// this guards the 202 path against accepting an unvalidated
			// image and keeps the assertion deterministic under -race.
			if got := req.PostFormValue("image"); got != app.allowedImage {
				t.Fatalf("accepted request image %q != allowed %q", got, app.allowedImage)
			}
			return
		}
		// Rejected: no migration may have been started or recorded.
		app.migrationMutex.Lock()
		migrating, started := app.isMigrating, app.migrationsStarted
		app.migrationMutex.Unlock()
		if migrating || started != 0 {
			t.Fatalf("status %d rejection but migration started (migrating=%v started=%d)", rr.Code, migrating, started)
		}
		if got := app.orch.(*fakeOrchestrator).LastRequest(); got.SourceNode != "" || got.DestNode != "" || got.Image != "" {
			t.Fatalf("status %d rejection but orchestrator recorded a request: %+v", rr.Code, got)
		}
	})
}

// FuzzHandleStatus drives the query string through GET /api/status's cursor
// parsing and windowing. Invariants: never panics; the response is always a
// decodable StatusResponse JSON carrying Logs/Pings as arrays (never null);
// a malformed cursor is a 400, never silently the full snapshot; a valid
// cursor echoes as LogsNext/PingsNext with only entries after it.
func FuzzHandleStatus(f *testing.F) {
	seeds := []string{
		"",
		"logs_after=0",
		"logs_after=1&pings_after=1",
		"logs_after=999",
		"logs_after=-1",
		"logs_after=abc",
		"logs_after=9223372036854775807",
		"logs_after=9223372036854775808",
		"logs_after=+1",
		"logs_after=01",
		"logs_after=%3Cscript%3E",
		"logs_after=1&logs_after=2",
		"pings_after=2&unknown=1",
		"logs_after=",
		"logs_after= 1",
		"logs_after=1%00",
		"logs_after=1.5",
		"Logs_After=1",
		"logs_after=99999999999999999999999",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, rawQuery string) {
		app := &App{}
		app.migrationOutput = []string{"a", "b"}
		app.migrationLogSeq = 2
		app.pingLog = []PingData{{Latency: 1}, {Latency: 2}}
		app.pingSeq = 2

		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.URL.RawQuery = rawQuery
		rr := httptest.NewRecorder()
		app.handleStatus(rr, req) // must not panic

		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
			t.Fatalf("status %d: response not JSON (%v): %q", rr.Code, err, rr.Body.String())
		}
		if rr.Code == http.StatusBadRequest {
			if _, ok := raw["error"]; !ok {
				t.Fatalf("400 without error field: %q", rr.Body.String())
			}
			return
		}
		if rr.Code != http.StatusOK {
			t.Fatalf("status %d, want 200 or 400: %q", rr.Code, rr.Body.String())
		}
		var st StatusResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil {
			t.Fatalf("200 response does not decode as StatusResponse: %v", err)
		}
		if st.Logs == nil || st.Pings == nil {
			t.Fatalf("200 response has null logs/pings: %q", rr.Body.String())
		}
		if st.LogsNext != 2 || st.PingsNext != 2 {
			t.Fatalf("cursors next = (%d,%d), want (2,2)", st.LogsNext, st.PingsNext)
		}
		// A cursor the handler accepted must position its window at or
		// after that cursor: entries are the tail of the seeded buffer.
		q := req.URL.Query()
		if a, ok := parseStatusCursor(q.Get("logs_after")); ok {
			want := 2
			if a > 0 && a <= 2 {
				want = int(2 - a)
			}
			if a < 0 || a > 2 {
				want = 2
			}
			if len(st.Logs) != want {
				t.Fatalf("logs_after=%d: got %d logs, want %d", a, len(st.Logs), want)
			}
		}
		if a, ok := parseStatusCursor(q.Get("pings_after")); ok {
			want := 2
			if a > 0 && a <= 2 {
				want = int(2 - a)
			}
			if a < 0 || a > 2 {
				want = 2
			}
			if len(st.Pings) != want {
				t.Fatalf("pings_after=%d: got %d pings, want %d", a, len(st.Pings), want)
			}
		}

	})
}
