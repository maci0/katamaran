package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/maci0/katamaran/internal/migcontract"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/orchestrator"
)

// waitMigrationDone polls until the migration goroutine finishes.
func waitMigrationDone(t *testing.T, app *App, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		app.migrationMutex.Lock()
		done := !app.isMigrating
		app.migrationMutex.Unlock()
		if done {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("migration did not complete within timeout")
}

func TestServeDrainsRequests(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := &App{orch: &fakeOrchestrator{}}
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	mux := app.newMux(false)
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		_, _ = w.Write([]byte("finished"))
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	defer srv.Close()
	done := make(chan error, 1)
	go func() { done <- app.serve(ctx, srv, listener) }()
	response := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Get("http://" + listener.Addr().String() + "/slow")
		if err == nil {
			defer resp.Body.Close()
			var body bytes.Buffer
			_, err = body.ReadFrom(resp.Body)
			if err == nil && body.String() != "finished" {
				err = fmt.Errorf("response body = %q", body.String())
			}
		}
		response <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not start")
	}
	cancel()
	deadline := time.After(5 * time.Second)
	for !app.draining.Load() {
		select {
		case <-deadline:
			t.Fatal("server did not enter draining state")
		case <-time.After(time.Millisecond):
		}
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness during shutdown = %d", w.Code)
	}
	select {
	case err := <-done:
		t.Fatalf("server returned before request finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release <- struct{}{}
	select {
	case err := <-response:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not finish")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not finish shutdown")
	}
}

func TestRun_Schema(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"schema"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), `"clispec":"0.3"`) || !strings.Contains(stdout.String(), buildinfo.Version) {
		t.Fatalf("schema code %d stdout %s stderr %s", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"-o", "json", "--nope"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), `"kind":"usage"`) {
		t.Fatalf("json usage code %d stderr %s", code, stderr.String())
	}
	stdout.Reset()
	code = Run(context.Background(), []string{"-o", "text", "--version"}, &stdout, &stderr)
	if code != 0 || strings.HasPrefix(stdout.String(), "{") {
		t.Fatalf("text version %d %q", code, stdout.String())
	}
}

func TestRun_Help(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--help"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d, want 0; stderr: %s", code, stderr.String())
	}
	// "Usage:" distinguishes the help banner from the version line, which also
	// contains "katamaran-dashboard".
	if !strings.Contains(stdout.String(), "Usage:") {
		t.Fatalf("expected usage output containing 'Usage:', got: %s", stdout.String())
	}
}

func TestRun_HelpShort(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"-h"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Usage:") {
		t.Fatalf("expected usage output containing 'Usage:', got: %s", stdout.String())
	}
}

func TestRun_Version(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--version"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), buildinfo.Version) {
		t.Fatalf("expected version %q in output, got: %s", buildinfo.Version, stdout.String())
	}
}

func TestRun_VersionShort(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"-v"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), buildinfo.Version) {
		t.Fatalf("expected version %q in output, got: %s", buildinfo.Version, stdout.String())
	}
}

func TestRun_UnexpectedArgs(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"foo", "bar"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "unexpected arguments") {
		t.Fatalf("expected unexpected args error, got: %s", stderr.String())
	}
}

func TestRun_UnknownFlag(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--nonexistent-flag"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "nonexistent-flag") {
		t.Fatalf("expected error mentioning unknown flag, got: %s", stderr.String())
	}
}

func TestRun_InvalidAddr(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--addr", "localhost"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "invalid --addr") {
		t.Fatalf("expected addr error, got: %s", stderr.String())
	}
}

func TestRun_InvalidLogFormat(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--log-format", "yaml"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "invalid log format") {
		t.Fatalf("expected log format error, got: %s", stderr.String())
	}
}

func TestRun_RequiresMigrationImage(t *testing.T) {
	origLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origLogger) })
	// A whitespace-only value passes the character allowlist and then can
	// never match a real image, so it must fail here rather than at the
	// first migrate request.
	for _, image := range []string{"", "   "} {
		t.Run(strconv.Quote(image), func(t *testing.T) {
			t.Setenv("KATAMARAN_MIGRATION_IMAGE", image)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			var stdout, stderr bytes.Buffer
			code := Run(ctx, []string{"--addr", "127.0.0.1:0"}, &stdout, &stderr)
			if code != 2 || !strings.Contains(stderr.String(), "KATAMARAN_MIGRATION_IMAGE is required") {
				t.Fatalf("code = %d, stderr = %q; want missing image configuration error", code, stderr.String())
			}
		})
	}
}

func TestRun_CaseInsensitiveLogFlags(t *testing.T) {
	t.Setenv("KATAMARAN_MIGRATION_IMAGE", "katamaran:dev")
	// Not parallel: SetupLogger calls slog.SetDefault.
	origLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origLogger) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Pre-cancel so the server shuts down immediately.
	var stdout, stderr bytes.Buffer
	// Port 0 lets the kernel pick a free port so the test never collides
	// with a real server on :8080.
	code := Run(ctx, []string{"--addr", "127.0.0.1:0", "--log-level", "INFO", "--log-format", "TEXT"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d, want 0; stderr: %s", code, stderr.String())
	}
}

// TestRun_PaddedAddrIsTrimmed pins the --addr trim: a padded value must
// validate AND listen (the trimmed form is what net.Listen dials).
// Without the trim it passed validation, then failed at listen with a
// host lookup error (exit 1) instead of serving.
func TestRun_PaddedAddrIsTrimmed(t *testing.T) {
	t.Setenv("KATAMARAN_MIGRATION_IMAGE", "katamaran:dev")
	origLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origLogger) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Pre-cancel so the server shuts down immediately.
	var stdout, stderr bytes.Buffer
	code := Run(ctx, []string{"--addr", " 127.0.0.1:0 "}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d, want 0; stderr: %s", code, stderr.String())
	}
}

// validMigrateForm returns url.Values with all required fields set to valid
// values. Tests can modify the returned form to inject specific bad values.
func validMigrateForm() url.Values {
	form := url.Values{}
	form.Set("source_node", "node1")
	form.Set("dest_node", "node2")
	form.Set("qmp_source", "/run/vc/vm/abc/qmp.sock")
	form.Set("qmp_dest", "/run/vc/vm/def/qmp.sock")
	form.Set("dest_ip", "10.0.0.2")
	form.Set("vm_ip", "10.244.1.5")
	form.Set("tap", "tap0_kata")
	form.Set("image", "katamaran:dev")
	return form
}

func TestValidTarget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		target string
		want   bool
	}{
		{"10.0.0.1", true},
		{"10.0.0.1:8080", true},
		{"[2001:db8::1]", true},
		{"[2001:db8::1]:8080", true},
		{"localhost", false},       // loopback
		{"127.0.0.1", false},       // loopback
		{"169.254.169.254", false}, // cloud metadata
		{"0.0.0.0", false},         // unspecified address
		{"224.0.0.1", false},       // multicast
		{"fe80::1", false},         // IPv6 link-local
		{"[ff02::1]", false},       // IPv6 link-local multicast
		{"[fd00:ec2::254]", false}, // AWS IMDS IPv6 alias
		{"100.100.100.200", false}, // Alibaba Cloud metadata (CGNAT range)
		{"-c1", false},             // flag injection
		{"10.0.0.1:0", false},      // invalid port
		{"10.0.0.1:65536", false},  // invalid port
		{"10.0.0.1:http", false},   // invalid port
		{"10.0.0.1; rm -rf /", false},
		{"evil.com@internal:8080", false},
		{"host#fragment", false},
		{"host%00encoded", false},
		{"10.0.0.1:8080/admin", false},               // path injection SSRF
		{strings.Repeat("a", maxTargetLen+1), false}, // exceeds length limit
	}
	for _, tt := range tests {
		if _, got := safeTargetIPs(t.Context(), tt.target); got != tt.want {
			t.Errorf("safeTargetIPs(%q) ok = %v, want %v", tt.target, got, tt.want)
		}
	}
}

func TestValidTarget_UnresolvableHostname(t *testing.T) {
	t.Parallel()
	// Unresolvable hostnames must be rejected (fail closed) to prevent
	// SSRF bypass via names that resolve differently at connect time.
	// RFC 2606: .invalid TLD is guaranteed to never resolve.
	if ips, ok := safeTargetIPs(t.Context(), "nonexistent-host.invalid"); ok {
		t.Errorf("safeTargetIPs should reject unresolvable hostnames, got %v", ips)
	}
}

func TestValidFormValue(t *testing.T) {
	t.Parallel()
	allowed := []string{"tap0", "10.0.0.1", "/run/vc/vm/sock", "katamaran:dev"}
	for _, v := range allowed {
		if !validFormValue(v) {
			t.Errorf("validFormValue(%q) = false, want true", v)
		}
	}
	rejected := []string{
		"tap0;ls",        // semicolon
		"val|cat",        // pipe
		"val&bg",         // ampersand
		"val$(cmd)",      // dollar
		"val`cmd`",       // backtick
		"val with space", // space
		"val\nnewline",   // newline
		strings.Repeat("a", orchestrator.MaxSafeArgValueLen+1), // exceeds length limit
	}
	for _, v := range rejected {
		if validFormValue(v) {
			t.Errorf("validFormValue(%q) = true, want false", v)
		}
	}
	if !validFormValue(strings.Repeat("a", orchestrator.MaxSafeArgValueLen)) {
		t.Error("validFormValue at orchestrator.MaxSafeArgValueLen should be accepted")
	}
}

func TestHandleMigrate_DowntimeInjection(t *testing.T) {
	t.Parallel()
	// Regression test: downtime must be a strict integer to keep value
	// safety guarantees on the Native orchestrator's argv-rendered
	// `--downtime <N>` flag (and on legacy migrate.sh's envsubst path).
	payloads := []string{
		"25;rm -rf /",        // shell command separator
		"25|cat /etc/passwd", // pipe
		"25$(whoami)",        // command substitution
		"25`id`",             // backtick substitution
		"abc",                // non-numeric
		"25.5",               // float
		"0",                  // zero (must be positive)
		"-1",                 // negative
		"60001",              // exceeds upper bound
	}

	for _, payload := range payloads {
		t.Run("downtime="+payload, func(t *testing.T) {
			t.Parallel()
			app := &App{}
			form := validMigrateForm()
			form.Set("downtime", payload)
			req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			app.handleMigrate(w, req)
			if w.Code != http.StatusBadRequest {
				t.Errorf("downtime=%q: got status %d, want 400", payload, w.Code)
			}
			app.migrationMutex.Lock()
			started := app.isMigrating
			app.migrationMutex.Unlock()
			if started {
				t.Errorf("downtime=%q: migration should not have started", payload)
			}
		})
	}
}

func TestHandleStatus_ReturnsJSON(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	w := httptest.NewRecorder()
	app.handleStatus(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %v", w.Code)
	}

	var status StatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatalf("failed to unmarshal status: %v", err)
	}
	if status.Migrating {
		t.Fatal("expected migrating=false for fresh app")
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", cc, "no-store")
	}
}

func TestHandleMigrate_TapNetnsValidated(t *testing.T) {
	t.Parallel()
	app := &App{}
	form := validMigrateForm()
	form.Set("tap_netns", "/proc/123/ns/net;evil")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for shell metachar in tap_netns, got %v", w.Code)
	}
}

func TestHandleStatus_IncludesLogsAndPings(t *testing.T) {
	t.Parallel()
	app := &App{}
	app.appendLog("test log")
	app.addPing(1.5, "")

	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	w := httptest.NewRecorder()
	app.handleStatus(w, req)

	var status StatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatalf("failed to unmarshal status: %v", err)
	}
	if len(status.Logs) != 1 || status.Logs[0] != "test log" {
		t.Fatalf("unexpected logs: %v", status.Logs)
	}
	if len(status.Pings) != 1 || status.Pings[0].Latency != 1.5 {
		t.Fatalf("unexpected pings: %v", status.Pings)
	}
}

// TestHandleStatus_MalformedCursorRejected pins that a cursor the endpoint
// cannot parse answers 400 naming the field. The previous behavior fell back
// to a full snapshot, so a client stuck on a bad cursor never learned why its
// incremental view was not advancing.
func TestHandleStatus_MalformedCursorRejected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, target, field string }{
		{"logs", "/api/status?logs_after=abc", "logs_after"},
		{"pings", "/api/status?pings_after=-1", "pings_after"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := &App{}
			app.appendLog("a log")
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			w := httptest.NewRecorder()
			app.handleStatus(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for malformed %s, got %v", tc.field, w.Code)
			}
			var resp map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("failed to unmarshal error body: %v", err)
			}
			if !strings.Contains(resp["error"], tc.field) {
				t.Fatalf("error %q does not name field %q", resp["error"], tc.field)
			}
		})
	}
}

// TestHandleStatus_UnknownQueryRejected pins that a query parameter the
// endpoint does not read answers 400 naming the field, the same contract the
// POST endpoints already give an unknown form field. Ignoring it would serve
// a full snapshot to a client that believed it had narrowed the response.
func TestHandleStatus_UnknownQueryRejected(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodGet, "/api/status?log_after=1", nil)
	w := httptest.NewRecorder()
	app.handleStatus(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown query parameter, got %v", w.Code)
	}
	if !strings.Contains(w.Body.String(), "log_after") {
		t.Fatalf("expected response to name the unknown field, got %s", w.Body.String())
	}
}

// TestHandleStatus_RepeatedCursorRejected pins that a cursor given twice is
// rejected rather than answered with whichever value Query().Get returns
// first. The client cannot tell which of its values was applied.
func TestHandleStatus_RepeatedCursorRejected(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodGet, "/api/status?logs_after=1&logs_after=5", nil)
	w := httptest.NewRecorder()
	app.handleStatus(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a repeated cursor, got %v", w.Code)
	}
	if !strings.Contains(w.Body.String(), "logs_after") {
		t.Fatalf("expected response to name the repeated field, got %s", w.Body.String())
	}
}

// TestHandleStatus_EmptyCursorAccepted pins that omitting a cursor, the
// documented full-snapshot request, still answers 200.
// TestHandleStatus_EmptyCursorAccepted pins empty cursors to the same
// contract as absent cursors: a full snapshot. The
// previous form asserted only the 200, so a regression that parsed ""
// as cursor 0 (delta=false vs after=0) would return an empty delta
// window with reset=false instead of "a log" and still pass — the
// client would then poll forever seeing no logs.
func TestHandleStatus_EmptyCursorAccepted(t *testing.T) {
	t.Parallel()
	app := &App{}
	app.appendLog("a log")
	app.addPing(1.25, "")
	req := httptest.NewRequest(http.MethodGet, "/api/status?logs_after=&pings_after=", nil)
	w := httptest.NewRecorder()
	app.handleStatus(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for empty cursors, got %v (body=%s)", w.Code, w.Body.String())
	}
	var got StatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode empty-cursor status: %v (body=%s)", err, w.Body.String())
	}
	if len(got.Logs) != 1 || got.Logs[0] != "a log" {
		t.Fatalf("empty cursor logs = %v, want [a log] (full snapshot)", got.Logs)
	}
	if len(got.Pings) != 1 || got.Pings[0].Latency != 1.25 {
		t.Fatalf("empty cursor pings = %v, want one 1.25 sample", got.Pings)
	}
	// Reset is only for a cursor outside the retained window; an absent
	// cursor (delta=false in cursorWindow) returns the full buffer with
	// reset=false, matching TestHandleStatus_DeltaLogsAndPings' baseline.
	if got.LogsReset || got.PingsReset {
		t.Fatalf("empty cursor reset = logs %v pings %v, want both false (full snapshot, no stale cursor)", got.LogsReset, got.PingsReset)
	}
	if got.LogsNext != 1 || got.PingsNext != 1 {
		t.Fatalf("empty cursor next = logs %d pings %d, want 1/1", got.LogsNext, got.PingsNext)
	}
}

// The parameter-free list endpoints must reject a query string the way
// /api/status rejects an unknown cursor: a name the handler never reads
// would otherwise be answered as a full listing, hiding the client bug.
func TestListEndpointsRejectQueryParams(t *testing.T) {
	t.Parallel()
	app := &App{}
	cases := []string{
		"/api/pods?namespace=default",
		"/api/nodes?label=kata",
		"/api/history?limit=10",
		"/api/history?limit=10&limit=20",
	}
	for _, path := range cases {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			app.newMux(false).ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %v (body=%s)", w.Code, w.Body.String())
			}
		})
	}
}

func TestHandleStatus_DeltaLogsAndPings(t *testing.T) {
	t.Parallel()
	app := &App{}
	app.appendLog("old log")
	app.addPing(1.5, "")

	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	w := httptest.NewRecorder()
	app.handleStatus(w, req)
	var baseline StatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &baseline); err != nil {
		t.Fatalf("failed to unmarshal baseline status: %v", err)
	}

	app.appendLog("new log")
	app.addPing(2.5, "")

	req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/status?logs_after=%d&pings_after=%d", baseline.LogsNext, baseline.PingsNext), nil)
	w = httptest.NewRecorder()
	app.handleStatus(w, req)
	var status StatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatalf("failed to unmarshal delta status: %v", err)
	}
	if len(status.Logs) != 1 || status.Logs[0] != "new log" {
		t.Fatalf("unexpected delta logs: %v", status.Logs)
	}
	if len(status.Pings) != 1 || status.Pings[0].Latency != 2.5 {
		t.Fatalf("unexpected delta pings: %v", status.Pings)
	}
	if status.LogsReset || status.PingsReset {
		t.Fatalf("unexpected reset flags: logs=%v pings=%v", status.LogsReset, status.PingsReset)
	}
	// The next cursor is the only thing a client has to resume from. A
	// window that returns the right lines but a cursor at or before the one
	// the client just sent makes every later poll re-deliver those lines.
	if status.LogsNext != baseline.LogsNext+1 || status.PingsNext != baseline.PingsNext+1 {
		t.Fatalf("next cursors = logs %d pings %d, want logs %d pings %d",
			status.LogsNext, status.PingsNext, baseline.LogsNext+1, baseline.PingsNext+1)
	}

	req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/status?logs_after=%d&pings_after=%d", status.LogsNext, status.PingsNext), nil)
	w = httptest.NewRecorder()
	app.handleStatus(w, req)
	var caught StatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &caught); err != nil {
		t.Fatalf("failed to unmarshal caught-up status: %v", err)
	}
	if len(caught.Logs) != 0 || len(caught.Pings) != 0 || caught.LogsReset || caught.PingsReset {
		t.Fatalf("caught-up poll re-delivered data: logs=%v pings=%v reset=%v/%v",
			caught.Logs, caught.Pings, caught.LogsReset, caught.PingsReset)
	}
	if caught.LogsNext != status.LogsNext || caught.PingsNext != status.PingsNext {
		t.Fatalf("caught-up cursors moved: logs %d->%d pings %d->%d",
			status.LogsNext, caught.LogsNext, status.PingsNext, caught.PingsNext)
	}
}

func TestHandleStatus_DeltaResetSignals(t *testing.T) {
	t.Parallel()
	app := &App{}
	app.appendLog("old log")
	app.addPing(1.5, "")

	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	w := httptest.NewRecorder()
	app.handleStatus(w, req)
	var baseline StatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &baseline); err != nil {
		t.Fatalf("failed to unmarshal baseline status: %v", err)
	}

	app.migrationMutex.Lock()
	app.migrationOutput = nil
	app.migrationLogSeq++
	app.migrationMutex.Unlock()
	app.loadgenMutex.Lock()
	app.pingLog = app.pingLog[:0]
	app.pingSeq++
	app.loadgenMutex.Unlock()
	app.appendLog("new log")
	app.addPing(2.5, "")

	req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/status?logs_after=%d&pings_after=%d", baseline.LogsNext, baseline.PingsNext), nil)
	w = httptest.NewRecorder()
	app.handleStatus(w, req)
	var status StatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatalf("failed to unmarshal reset status: %v", err)
	}
	if !status.LogsReset || !status.PingsReset {
		t.Fatalf("expected reset flags, got logs=%v pings=%v", status.LogsReset, status.PingsReset)
	}
	if len(status.Logs) != 1 || status.Logs[0] != "new log" {
		t.Fatalf("unexpected reset logs: %v", status.Logs)
	}
	if len(status.Pings) != 1 || status.Pings[0].Latency != 2.5 {
		t.Fatalf("unexpected reset pings: %v", status.Pings)
	}
}

func TestMux_MethodNotAllowed(t *testing.T) {
	t.Parallel()
	app := &App{}
	mux := app.newMux(false)

	tests := []struct {
		method string
		path   string
		allow  string
	}{
		{http.MethodPost, "/api/status", "GET, HEAD"},
		{http.MethodGet, "/api/ping", "POST"},
		{http.MethodGet, "/api/httpgen", "POST"},
		{http.MethodGet, "/api/migrate", "POST"},
		{http.MethodGet, "/api/migrate/stop", "POST"},
		{http.MethodPost, "/api/history", "GET, HEAD"},
		{http.MethodGet, "/api/ping/stop", "POST"},
		{http.MethodGet, "/api/httpgen/stop", "POST"},
		{http.MethodPost, "/api/pods", "GET, HEAD"},
		{http.MethodPost, "/api/nodes", "GET, HEAD"},
		{http.MethodPost, "/healthz", ""},
		{http.MethodPost, "/", ""},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(tt.method, tt.path, nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusMethodNotAllowed {
				t.Fatalf("expected 405, got %v", w.Code)
			}
			if allow := w.Header().Get("Allow"); allow == "" {
				t.Fatal("expected Allow header to be set")
			} else if tt.allow != "" && allow != tt.allow {
				t.Fatalf("Allow header = %q, want %q (must advertise exactly the registered methods)", allow, tt.allow)
			}
			if strings.HasPrefix(tt.path, "/api/") {
				if ct := w.Header().Get("Content-Type"); ct != "application/json" {
					t.Fatalf("expected JSON Content-Type for API 405, got %q", ct)
				}
				var resp map[string]string
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("failed to unmarshal API 405 response: %v", err)
				}
				if resp["error"] == "" {
					t.Fatal("expected API 405 response to include error")
				}
			}
		})
	}
}

func TestMux_NotFound(t *testing.T) {
	t.Parallel()
	app := &App{}
	mux := app.newMux(false)

	for _, path := range []string{"/api/nonexistent", "/nonexistent"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusNotFound {
				t.Fatalf("expected 404, got %v", w.Code)
			}
			if strings.HasPrefix(path, "/api/") {
				if ct := w.Header().Get("Content-Type"); ct != "application/json" {
					t.Fatalf("expected JSON Content-Type for API 404, got %q", ct)
				}
				var resp map[string]string
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("failed to unmarshal API 404 response: %v", err)
				}
				if resp["error"] == "" {
					t.Fatal("expected API 404 response to include error")
				}
			}
		})
	}
}

func TestHandlePingStart_InvalidTarget(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodPost, "/api/ping?target=-invalid", nil)
	w := httptest.NewRecorder()
	app.handlePingStart(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid target, got %v", w.Code)
	}
}

func TestHandlePingStart_QueryTargetWithEmptyBodyIgnoresContentType(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodPost, "/api/ping?target=-invalid", nil)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	app.handlePingStart(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid query target, got %v", w.Code)
	}
}

func TestHandlePingStart_MissingTarget(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodPost, "/api/ping", nil)
	w := httptest.NewRecorder()
	app.handlePingStart(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing target, got %v", w.Code)
	}
}

// TestHandleLoadgenStart_UnknownFieldRejected pins that both loadgen start
// endpoints apply the same one-field allowlist to the query string they
// already apply to the form body. A typo in either transport must answer 400
// instead of silently starting a generator with a defaulted target.
func TestHandleLoadgenStart_UnknownFieldRejected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, target string
		handler      func(*App, http.ResponseWriter, *http.Request)
	}{
		{"ping query", "/api/ping?target=192.0.2.1&targt=192.0.2.2", (*App).handlePingStart},
		{"ping body", "/api/ping", (*App).handlePingStart},
		{"httpgen query", "/api/httpgen?target=192.0.2.1&targt=192.0.2.2", (*App).handleHTTPStart},
		{"httpgen body", "/api/httpgen", (*App).handleHTTPStart},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := &App{}
			t.Cleanup(func() { stopLoadgenAndWait(t, app) })
			var body io.Reader
			if tc.target == "/api/ping" || tc.target == "/api/httpgen" {
				body = strings.NewReader("target=192.0.2.1&targt=192.0.2.2")
			}
			req := httptest.NewRequest(http.MethodPost, tc.target, body)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			tc.handler(app, w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for unknown field, got %v", w.Code)
			}
			var resp map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("failed to unmarshal error body: %v", err)
			}
			if !strings.Contains(resp["error"], "targt") {
				t.Fatalf("error %q does not name the unknown field", resp["error"])
			}
		})
	}
}

func TestHandlePingStart_ReapsAfterOutputEnds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output string
	}{
		{name: "EOF", output: "exec 1>&-\n"},
		{name: "scanner limit", output: "printf '%s' '" + strings.Repeat("x", scannerMaxSize) + "'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\n" + tc.output + "exec sleep 30\n"
			if err := os.WriteFile(filepath.Join(dir, "ping"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			app := &App{}
			waitDone := func(timeout time.Duration) bool {
				deadline := time.Now().Add(timeout)
				for time.Now().Before(deadline) {
					app.loadgenMutex.Lock()
					running := app.loadgenRunning
					app.loadgenMutex.Unlock()
					if !running {
						return true
					}
					time.Sleep(10 * time.Millisecond)
				}
				return false
			}
			t.Cleanup(func() {
				app.stopLoadgen()
				if !waitDone(5 * time.Second) {
					t.Error("ping worker did not exit after cancellation")
				}
			})
			r := httptest.NewRequest(http.MethodPost, "/api/ping", strings.NewReader("target=10.0.0.1"))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			app.handlePingStart(w, r)
			if w.Code != http.StatusAccepted {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}
			if !waitDone(2 * time.Second) {
				t.Fatal("ping worker retained its child after output ended")
			}
		})
	}
}

// TestHandlePingStart_RecordsCLocaleLatency drives the real ping handler with
// a stub that only emits the C-locale latency line when LC_ALL=C, pinning the
// subprocess locale contract that pingRe and ParseFloat depend on.
func TestHandlePingStart_RecordsCLocaleLatency(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$LC_ALL\" != C ] || [ \"$LANG\" != C ]; then\n" +
		"  echo 'unreachable from 10.0.0.1'\n" +
		"  exec sleep 30\n" +
		"fi\n" +
		"# iputils refuses a fractional -i for an unprivileged caller, which is\n" +
		"# how the dashboard image runs. Walk the real flags so the assertion\n" +
		"# pins the interval the handler hands ping, not a fixed argv slot.\n" +
		"prev=\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$prev\" = -i ]; then\n" +
		"    case \"$a\" in\n" +
		"      *.?*) echo 'ping: cannot flood; minimal interval allowed for user is 200ms' >&2; exec sleep 30 ;;\n" +
		"    esac\n" +
		"  fi\n" +
		"  prev=$a\n" +
		"done\n" +
		"echo '64 bytes from 10.0.0.1: icmp_seq=1 ttl=64 time=0.123 ms'\n" +
		"exec sleep 30\n"
	if err := os.WriteFile(filepath.Join(dir, "ping"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LANG", "zh_CN.UTF-8")
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })

	r := httptest.NewRequest(http.MethodPost, "/api/ping?target=10.0.0.1", nil)
	w := httptest.NewRecorder()
	app.handlePingStart(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		app.loadgenMutex.Lock()
		samples := slices.Clone(app.pingLog)
		app.loadgenMutex.Unlock()
		if len(samples) > 0 {
			if samples[0].Error != "" {
				t.Fatalf("latency sample error = %q, want none", samples[0].Error)
			}
			if samples[0].Latency != 0.123 {
				t.Fatalf("latency = %v, want 0.123", samples[0].Latency)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no ping sample recorded")
}

// TestHandlePingStart_IPv6UsesPing6 pins the family flag: an IPv6 target
// must reach ping as `ping -i <n> -6 <addr>`, not bare `ping <addr>`, which
// iputils builds may treat as IPv4-only.
func TestHandlePingStart_IPv6UsesPing6(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do if [ \"$a\" = -6 ]; then echo '64 bytes from 2001:db8::1: icmp_seq=1 ttl=64 time=0.321 ms'; exec sleep 30; fi; done\n" +
		"echo 'no -6 flag' >&2; exec sleep 30\n"
	if err := os.WriteFile(filepath.Join(dir, "ping"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })
	r := httptest.NewRequest(http.MethodPost, "/api/ping?target=2001:db8::1", nil)
	w := httptest.NewRecorder()
	app.handlePingStart(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		app.loadgenMutex.Lock()
		samples := slices.Clone(app.pingLog)
		app.loadgenMutex.Unlock()
		if len(samples) > 0 {
			if samples[0].Latency != 0.321 {
				t.Fatalf("latency = %v, want 0.321 (ping -6 not used)", samples[0].Latency)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no ping sample recorded for IPv6 target")
}

func TestHandlePingStart_ValidTarget(t *testing.T) {
	// IPv4 counterpart of TestHandlePingStart_IPv6UsesPing6 above.
	t.Parallel()
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })
	req := httptest.NewRequest(http.MethodPost, "/api/ping?target=192.0.2.1", nil)
	w := httptest.NewRecorder()
	app.handlePingStart(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %v", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want %q", ct, "application/json")
	}
	var pingResp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &pingResp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if pingResp["message"] != "Ping load generator started" {
		t.Errorf("message = %q, want %q", pingResp["message"], "Ping load generator started")
	}
}

func TestHandlePingStart_StripsPort(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })
	req := httptest.NewRequest(http.MethodPost, "/api/ping?target=192.0.2.1:8080", nil)
	w := httptest.NewRecorder()
	app.handlePingStart(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for target with port, got %v", w.Code)
	}
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp["target"] != "192.0.2.1" {
		t.Fatalf("target = %q, want %q", resp["target"], "192.0.2.1")
	}
}

func TestHandlePingStart_AlreadyRunning(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })
	req := httptest.NewRequest(http.MethodPost, "/api/ping?target=192.0.2.1", nil)
	w := httptest.NewRecorder()
	app.handlePingStart(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("first start: expected 202, got %v", w.Code)
	}

	// Idempotent replay: the same start again (double-click, lost
	// 202) replays the accepted start instead of a 409 or a second
	// generator.
	req2 := httptest.NewRequest(http.MethodPost, "/api/ping?target=192.0.2.1", nil)
	w2 := httptest.NewRecorder()
	app.handlePingStart(w2, req2)
	if w2.Code != http.StatusAccepted {
		t.Fatalf("duplicate start (same target): expected 202 replay, got %v", w2.Code)
	}

	// A start naming a different target while one runs is a genuine
	// conflict, still 409.
	req3 := httptest.NewRequest(http.MethodPost, "/api/ping?target=192.0.2.2", nil)
	w3 := httptest.NewRecorder()
	app.handlePingStart(w3, req3)
	if w3.Code != http.StatusConflict {
		t.Fatalf("different-target start: expected 409, got %v", w3.Code)
	}
}

// TestHandlePingStop_WhileRunningThenRestart pins the full loadgen lifecycle:
// stopping a RUNNING generator must report stopped=true, actually clear
// loadgenRunning once the generator goroutine exits, and allow a subsequent
// start. A regression that leaks loadgenRunning=true would permanently 409
// every future start while this test fails.
func TestHandlePingStop_WhileRunningThenRestart(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })

	req := httptest.NewRequest(http.MethodPost, "/api/ping?target=192.0.2.1", nil)
	w := httptest.NewRecorder()
	app.handlePingStart(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start: expected 202, got %v", w.Code)
	}

	stopReq := httptest.NewRequest(http.MethodPost, "/api/ping/stop", nil)
	stopW := httptest.NewRecorder()
	app.handleLoadgenStop(stopW, stopReq)
	if stopW.Code != http.StatusOK {
		t.Fatalf("stop: expected 200, got %v", stopW.Code)
	}
	var stopResp struct {
		Message     string `json:"message"`
		Stopped     bool   `json:"stopped"`
		LoadgenType string `json:"loadgen_type"`
	}
	if err := json.Unmarshal(stopW.Body.Bytes(), &stopResp); err != nil {
		t.Fatalf("unmarshal stop response: %v (body=%s)", err, stopW.Body.String())
	}
	if !stopResp.Stopped {
		t.Fatal("stopped = false, want true (a generator was running)")
	}
	if stopResp.LoadgenType != "ping" {
		t.Fatalf("loadgen_type = %q, want %q", stopResp.LoadgenType, "ping")
	}

	// The generator goroutine clears the flag on exit; give it a bounded
	// window rather than assuming immediate teardown.
	deadline := time.Now().Add(5 * time.Second)
	for {
		app.loadgenMutex.Lock()
		running := app.loadgenRunning
		app.loadgenMutex.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("loadgenRunning still true after stop; generator goroutine never cleared it")
		}
		time.Sleep(10 * time.Millisecond)
	}

	restartReq := httptest.NewRequest(http.MethodPost, "/api/ping?target=192.0.2.1", nil)
	restartW := httptest.NewRecorder()
	app.handlePingStart(restartW, restartReq)
	if restartW.Code != http.StatusAccepted {
		t.Fatalf("restart after stop: expected 202, got %v", restartW.Code)
	}
}

func TestHandleHTTPStart_AlreadyRunning(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })
	req := httptest.NewRequest(http.MethodPost, "/api/httpgen?target=192.0.2.1", nil)
	w := httptest.NewRecorder()
	app.handleHTTPStart(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("first start: expected 202, got %v", w.Code)
	}

	// Idempotent replay: same type and target replays the accepted
	// start (202) instead of 409ing a retry.
	req2 := httptest.NewRequest(http.MethodPost, "/api/httpgen?target=192.0.2.1", nil)
	w2 := httptest.NewRecorder()
	app.handleHTTPStart(w2, req2)
	if w2.Code != http.StatusAccepted {
		t.Fatalf("duplicate start (same target): expected 202 replay, got %v", w2.Code)
	}

	// A different target (or the other generator type) while running
	// is a genuine conflict.
	req3 := httptest.NewRequest(http.MethodPost, "/api/httpgen?target=192.0.2.2", nil)
	w3 := httptest.NewRecorder()
	app.handleHTTPStart(w3, req3)
	if w3.Code != http.StatusConflict {
		t.Fatalf("different-target start: expected 409, got %v", w3.Code)
	}
	req4 := httptest.NewRequest(http.MethodPost, "/api/ping?target=192.0.2.1", nil)
	w4 := httptest.NewRecorder()
	app.handlePingStart(w4, req4)
	if w4.Code != http.StatusConflict {
		t.Fatalf("different-type start: expected 409, got %v", w4.Code)
	}
}

func TestHandleHTTPStart_InvalidTarget(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodPost, "/api/httpgen?target=-evil", nil)
	w := httptest.NewRecorder()
	app.handleHTTPStart(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid target, got %v", w.Code)
	}
}

func TestHandleHTTPStart_InvalidPort(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodPost, "/api/httpgen?target=192.0.2.1:70000", nil)
	w := httptest.NewRecorder()
	app.handleHTTPStart(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid target port, got %v", w.Code)
	}
}

func TestSafeDialContext_BlocksUnsafeAddress(t *testing.T) {
	t.Parallel()
	_, err := safeDialContext(context.Background(), "tcp", "127.0.0.1:80")
	if !errors.Is(err, errUnsafeTargetIP) {
		t.Fatalf("expected unsafe target error, got %v", err)
	}
}

func TestSafeDialContext_MalformedAddress(t *testing.T) {
	t.Parallel()
	// No port: SplitHostPort must reject before any DNS work or dialing.
	if _, err := safeDialContext(context.Background(), "tcp", "192.0.2.1"); err == nil {
		t.Fatal("expected error for address without a port")
	}
}

// TestSafeDialContext_ConnectsToSafeAddress pins the success path of the
// HTTP load generator's dialer: an address that passes the SSRF screen must
// actually connect. The blocklist forbids loopback, so the listener is bound
// to a non-loopback IP the host itself owns; without one (common in
// single-homed sandboxes) there is no safe address to dial and the test
// skips rather than failing.
func TestSafeDialContext_ConnectsToSafeAddress(t *testing.T) {
	t.Parallel()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skipf("cannot enumerate interface addresses: %v", err)
	}
	var hostIP net.IP
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || !ipnet.IP.IsGlobalUnicast() {
			continue
		}
		if blockedTargetIP(ipnet.IP) {
			continue
		}
		hostIP = ipnet.IP
		break
	}
	if hostIP == nil {
		t.Skip("no non-blocked interface address available to bind a listener on")
	}

	l, err := net.Listen("tcp", net.JoinHostPort(hostIP.String(), "0"))
	if err != nil {
		t.Skipf("cannot listen on %s: %v", hostIP, err)
	}
	t.Cleanup(func() { _ = l.Close() })

	// Accept in the background so a dialer that returns a non-connected
	// conn (or one to the wrong peer) fails instead of passing on err==nil.
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			accepted <- nil
			return
		}
		accepted <- c
	}()
	conn, err := safeDialContext(context.Background(), "tcp", l.Addr().String())
	if err != nil {
		t.Fatalf("safeDialContext(%s) = %v, want successful connection", l.Addr(), err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if conn.RemoteAddr().String() != l.Addr().String() {
		t.Fatalf("dialed peer = %s, want listener %s", conn.RemoteAddr(), l.Addr())
	}
	select {
	case srv := <-accepted:
		if srv == nil {
			t.Fatal("listener accept failed; dialer did not connect")
		}
		t.Cleanup(func() { _ = srv.Close() })
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatalf("write on dialed conn: %v", err)
		}
		buf := make([]byte, 4)
		_ = srv.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(srv, buf); err != nil || string(buf) != "ping" {
			t.Fatalf("accepted conn read %q err=%v, want ping", buf, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dialer returned a conn but listener never accepted; not a real connection")
	}
}

func TestHandleHTTPStart_MissingTarget(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodPost, "/api/httpgen", nil)
	w := httptest.NewRecorder()
	app.handleHTTPStart(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing target, got %v", w.Code)
	}
}

func TestHandleHTTPStart_ValidTarget(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })
	req := httptest.NewRequest(http.MethodPost, "/api/httpgen?target=192.0.2.1", nil)
	w := httptest.NewRecorder()
	app.handleHTTPStart(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %v", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want %q", ct, "application/json")
	}
	var httpResp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &httpResp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if httpResp["message"] != "HTTP load generator started" {
		t.Errorf("message = %q, want %q", httpResp["message"], "HTTP load generator started")
	}
}

func TestHandleMigrate_AcceptsValidRequest(t *testing.T) {
	t.Parallel()
	fake := dummyOrchestrator(t)
	app := &App{orch: fake}
	t.Cleanup(func() {
		app.migrationMutex.Lock()
		if app.migrationCancel != nil {
			app.migrationCancel()
		}
		app.migrationMutex.Unlock()
	})
	form := validMigrateForm()
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %v", w.Code)
	}
	waitMigrationDone(t, app, 5*time.Second)
	got := fake.LastRequest()
	if got.SourceNode != "node1" || got.DestNode != "node2" {
		t.Fatalf("nodes = (%q, %q), want (node1, node2)", got.SourceNode, got.DestNode)
	}
	if got.SourceQMP != "/run/vc/vm/abc/qmp.sock" || got.DestQMP != "/run/vc/vm/def/qmp.sock" {
		t.Fatalf("QMP sockets = (%q, %q), want form values", got.SourceQMP, got.DestQMP)
	}
	if got.DestIP != "10.0.0.2" || got.VMIP != "10.244.1.5" {
		t.Fatalf("IPs = (%q, %q), want (10.0.0.2, 10.244.1.5)", got.DestIP, got.VMIP)
	}
	if got.TapIface != "tap0_kata" || got.Image != "katamaran:dev" {
		t.Fatalf("tap/image = (%q, %q), want (tap0_kata, katamaran:dev)", got.TapIface, got.Image)
	}
	// The form has no multifd field; the dashboard must submit the CLI
	// default so Jobs do not render --multifd-channels 0 (disabled).
	if got.MultifdChannels != migcontract.DefaultMultifdChannels {
		t.Fatalf("multifdChannels = %d, want %d (migcontract.DefaultMultifdChannels)", got.MultifdChannels, migcontract.DefaultMultifdChannels)
	}
}

// TestHandleMigrate_WatchLostMarksError pins the failure classification for
// a watch stream that dies before any terminal phase: the UI must report an
// error ("watch closed without terminal status"), not success, and the
// watch-lost counter must advance. A regression here would show a dead
// migration as still-running or successful.
func TestHandleMigrate_WatchLostMarksError(t *testing.T) {
	t.Parallel()
	app := &App{orch: newFakeOrchestrator("watchlost")}
	t.Cleanup(func() {
		app.migrationMutex.Lock()
		if app.migrationCancel != nil {
			app.migrationCancel()
		}
		app.migrationMutex.Unlock()
	})
	beforeWatchLost := dashboardMigrationWatchLostTotal.Value()

	form := validMigrateForm()
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %v", w.Code)
	}
	waitMigrationDone(t, app, 5*time.Second)

	app.migrationMutex.Lock()
	defer app.migrationMutex.Unlock()
	if app.lastMigrationResult != "error" {
		t.Fatalf("lastMigrationResult = %q, want %q", app.lastMigrationResult, "error")
	}
	if app.lastMigrationError != "watch closed without terminal status" {
		t.Fatalf("lastMigrationError = %q, want %q", app.lastMigrationError, "watch closed without terminal status")
	}
	if delta := dashboardMigrationWatchLostTotal.Value() - beforeWatchLost; delta < 1 {
		t.Fatalf("dashboard_migration_watch_lost_total delta = %d, want >= 1", delta)
	}
}

// The terminal "Migration finished" line is where an operator lands from
// an alert; it must carry orchestrator_id (the ID the migration Jobs log
// under) alongside the dashboard's migration_id, or the dashboard-to-pod-log
// pivot breaks exactly on the failure line.
func TestHandleMigrate_FinishedLogCarriesOrchestratorID(t *testing.T) {
	// Not parallel: swaps slog.Default() (same pattern as
	// TestRunOrchestratorThrottlesProgressLogging). runOrchestrator is
	// called directly, synchronously, so the JSON handler's writes to buf
	// never race a parallel test reading slog.Default().
	origLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origLogger) })
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	app := &App{startTime: time.Now()}
	app.runOrchestrator(t.Context(), nil, newFakeOrchestrator("fail"), orchestrator.Request{
		SourceNode: "node-a",
		DestNode:   "node-b",
		DestIP:     "10.0.0.5",
		Image:      "katamaran:dev",
		SourcePod:  &orchestrator.PodRef{Name: "src", Namespace: "default"},
	}, "migration-1", "request-1")
	found := false
	for _, line := range bytes.Split(buf.Bytes(), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		if entry["msg"] == "Migration finished" {
			oid, _ := entry["orchestrator_id"].(string)
			if oid == "" {
				t.Fatalf("Migration finished line lacks orchestrator_id: %s", line)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("no Migration finished log line captured; output: %s", buf.String())
	}
}

func TestHandleMigrate_RejectsShellMetachars(t *testing.T) {
	t.Parallel()
	app := &App{}
	form := validMigrateForm()
	form.Set("source_node", "node1;evil")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for shell metachar in form value, got %v", w.Code)
	}
}

func TestHandleMigrate_RejectsDisallowedImage(t *testing.T) {
	t.Parallel()
	app := &App{allowedImage: "localhost/katamaran:dev"}
	form := validMigrateForm()
	form.Set("image", "evil.example/katamaran:dev")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed image, got %v", w.Code)
	}
	app.migrationMutex.Lock()
	started := app.isMigrating
	app.migrationMutex.Unlock()
	if started {
		t.Fatal("migration should not start with a disallowed image")
	}
}

func TestHandleMigrate_MissingRequiredField(t *testing.T) {
	t.Parallel()
	app := &App{}
	form := url.Values{}
	form.Add("source_node", "node1")
	form.Add("dest_node", "node2")
	// Missing qmp_source, qmp_dest, dest_ip.
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing required field, got %v", w.Code)
	}
}

func TestHandleMigrate_PodModeRequiresNameWhenNamespaceProvided(t *testing.T) {
	t.Parallel()
	app := &App{}
	form := url.Values{}
	form.Set("source_pod_namespace", "default")
	form.Set("dest_node", "node2")
	form.Set("image", "katamaran:dev")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for partial source pod ref, got %v", w.Code)
	}
	if !strings.Contains(w.Body.String(), "source_pod_name") {
		t.Fatalf("expected error to mention source_pod_name, got %s", w.Body.String())
	}
}

func TestHandleMigrate_RejectsPartialDestPodRef(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		setField  string
		setValue  string
		wantField string
	}{
		{"name without namespace", "dest_pod_name", "dest", "dest_pod_namespace"},
		{"namespace without name", "dest_pod_namespace", "default", "dest_pod_name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app := &App{}
			form := validMigrateForm()
			form.Set(tt.setField, tt.setValue)
			req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			app.handleMigrate(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for partial dest pod ref, got %v", w.Code)
			}
			if !strings.Contains(w.Body.String(), tt.wantField) {
				t.Fatalf("expected error to mention %s, got %s", tt.wantField, w.Body.String())
			}
		})
	}
}

func TestHandleMigrate_DuplicatePrevented(t *testing.T) {
	t.Parallel()
	app := &App{orch: slowOrchestrator(t)}
	t.Cleanup(func() {
		app.migrationMutex.Lock()
		if app.migrationCancel != nil {
			app.migrationCancel()
		}
		app.migrationMutex.Unlock()
	})

	form := validMigrateForm()
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("first migration: expected 202, got %v", w.Code)
	}

	// Attempt second migration while first is running.
	req2 := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w2 := httptest.NewRecorder()
	app.handleMigrate(w2, req2)
	if w2.Code != http.StatusConflict {
		t.Fatalf("duplicate migration: expected 409, got %v", w2.Code)
	}
	app.migrationMutex.Lock()
	cancel := app.migrationCancel
	app.migrationMutex.Unlock()
	if cancel != nil {
		cancel()
	}
	waitMigrationDone(t, app, 5*time.Second)
}

func TestHandleMigrateStop_ReturnsBody(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodPost, "/api/migrate/stop", nil)
	w := httptest.NewRecorder()
	app.handleMigrateStop(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %v", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want %q", ct, "application/json")
	}
	var migStopResp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &migStopResp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if migStopResp["message"] != "Migration stop requested" {
		t.Errorf("message = %q, want %q", migStopResp["message"], "Migration stop requested")
	}
	if migStopResp["stopped"] != false {
		t.Errorf("stopped = %v, want false (no migration was running)", migStopResp["stopped"])
	}
}

func TestHandleMigrateStop_RejectsNonFormBody(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodPost, "/api/migrate/stop", strings.NewReader(`{"note":"stop"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	app.handleMigrateStop(w, req)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415, got %v (body=%s)", w.Code, w.Body.String())
	}
}

func TestHandleLoadgenStop_ReturnsBody(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodPost, "/api/ping/stop", nil)
	w := httptest.NewRecorder()
	app.handleLoadgenStop(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %v", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want %q", ct, "application/json")
	}
	var loadStopResp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &loadStopResp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if loadStopResp["message"] != "Load generator stop requested" {
		t.Errorf("message = %q, want %q", loadStopResp["message"], "Load generator stop requested")
	}
	if loadStopResp["stopped"] != false {
		t.Errorf("stopped = %v, want false (no loadgen was running)", loadStopResp["stopped"])
	}
}

func TestHandleLoadgenStop_RejectsNonFormBody(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodPost, "/api/ping/stop", strings.NewReader(`{"note":"stop"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	app.handleLoadgenStop(w, req)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415, got %v (body=%s)", w.Code, w.Body.String())
	}
}

func TestSecurityHeaders(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := securityHeaders(inner)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	checks := map[string]string{
		"Strict-Transport-Security": "max-age=63072000; includeSubDomains",
		"X-Frame-Options":           "DENY",
		"X-Content-Type-Options":    "nosniff",
		"Referrer-Policy":           "strict-origin-when-cross-origin",
		"Permissions-Policy":        "camera=(), microphone=(), geolocation=()",
		"X-XSS-Protection":          "0",
	}
	for header, want := range checks {
		if got := w.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	if csp := w.Header().Get("Content-Security-Policy"); csp == "" {
		t.Error("Content-Security-Policy header missing")
	} else if strings.Contains(csp, "cdn.tailwindcss.com") || strings.Contains(csp, "jsdelivr") {
		t.Errorf("Content-Security-Policy still allowlists remote script hosts after vendoring: %q", csp)
	}
}

// TestMux_ServesHome pins the GET /{$} route: the dashboard's main page is
// the embedded index.html served via ServeContent, so it must come back as
// 200 text/html carrying exactly the embedded bytes (the same document the
// vendored-assets contract below keeps CDN-free).
func TestMux_ServesHome(t *testing.T) {
	t.Parallel()
	app := &App{startTime: time.Now()}
	mux := app.newMux(false)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(method, "/", nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("expected 200, got %v", w.Code)
			}
			if ct := w.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
				t.Errorf("Content-Type = %q, want %q", ct, "text/html; charset=utf-8")
			}
			if method == http.MethodGet && w.Body.Len() == 0 {
				t.Fatal("index body is empty")
			}
		})
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if !bytes.Equal(w.Body.Bytes(), indexHTML) {
		t.Fatalf("GET / served %d bytes, want the embedded index.html (%d bytes)", w.Body.Len(), len(indexHTML))
	}
}

// TestMux_ServesHomeNoConditionalValidators pins that the embedded page
// carries no Last-Modified: a startTime-derived stamp let ServeContent
// answer 304 to a client whose cached LM (minted by a previous pod,
// possibly with a stepped-back clock) was at or after this process's
// start, so a redeployed dashboard kept serving the stale document.
func TestMux_ServesHomeNoConditionalValidators(t *testing.T) {
	t.Parallel()
	app := &App{startTime: time.Now()}
	mux := app.newMux(false)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("If-Modified-Since", time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).Format(http.TimeFormat))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("future If-Modified-Since: got %d, want 200 (embedded page has no modtime)", w.Code)
	}
	if lm := w.Header().Get("Last-Modified"); lm != "" {
		t.Errorf("Last-Modified = %q, want empty for embedded content", lm)
	}
}

func TestMux_ServesChartLicense(t *testing.T) {
	t.Parallel()
	app := &App{}
	mux := app.newMux(false)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, "/assets/chart-4.5.1.LICENSE.txt", nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("expected 200, got %v", w.Code)
			}
			if ct := w.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
				t.Errorf("Content-Type = %q, want text/plain; charset=utf-8", ct)
			}
			if method == http.MethodHead {
				if w.Body.Len() != 0 {
					t.Error("HEAD response contains a body")
				}
				return
			}
			for _, notice := range []string{
				"Chart.js v4.5.1",
				"Copyright (c) 2014-2024 Chart.js Contributors",
				"@kurkle/color v0.3.2",
				"Copyright (c) 2018-2021 Jukka Kurkela",
				"Permission is hereby granted, free of charge",
				"The above copyright notice and this permission notice shall be included",
				"THE SOFTWARE IS PROVIDED \"AS IS\"",
			} {
				if !strings.Contains(w.Body.String(), notice) {
					t.Errorf("license response missing %q", notice)
				}
			}
		})
	}
}

func TestMux_ServesVendoredAssets(t *testing.T) {
	t.Parallel()
	app := &App{}
	mux := app.newMux(false)

	for _, path := range []string{"/assets/tailwind-3.4.17.js", "/assets/chart-4.5.1.min.js"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("expected 200, got %v", w.Code)
			}
			if ct := w.Header().Get("Content-Type"); ct != "text/javascript; charset=utf-8" {
				t.Errorf("Content-Type = %q, want %q", ct, "text/javascript; charset=utf-8")
			}
			if cc := w.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
				t.Errorf("Cache-Control = %q, want immutable caching for versioned asset", cc)
			}
			if w.Body.Len() == 0 {
				t.Error("asset body is empty")
			}
			licensePath := strings.TrimSuffix(strings.TrimSuffix(path, ".js"), ".min") + ".LICENSE.txt"
			if link := w.Header().Get("Link"); link != "<"+licensePath+">; rel=\"license\"" {
				t.Errorf("Link = %q, want license reference to %s", link, licensePath)
			}
			licenseResponse := httptest.NewRecorder()
			mux.ServeHTTP(licenseResponse, httptest.NewRequest(http.MethodGet, licensePath, nil))
			if licenseResponse.Code != http.StatusOK {
				t.Fatalf("license status = %d, want 200", licenseResponse.Code)
			}
			if ct := licenseResponse.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
				t.Errorf("license Content-Type = %q", ct)
			}
			if !strings.Contains(licenseResponse.Body.String(), "Permission is hereby granted, free of charge") {
				t.Error("license response lacks permission notice")
			}
		})
	}

	t.Run("unknown asset 404", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest(http.MethodGet, "/assets/evil.js", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for unregistered asset path, got %v", w.Code)
		}
	})

	// The provenance record travels in the binary for auditors, not over the
	// wire: newMux registers each vendored file by name, so nothing else under
	// assets/ has a route to it.
	t.Run("provenance manifests are not served", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{assetChecksumsFile, assetProvenanceDoc} {
			req := httptest.NewRequest(http.MethodGet, "/assets/"+name, nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusNotFound {
				t.Errorf("GET /assets/%s = %d, want 404", name, w.Code)
			}
		}
	})
}

// TestIndexHTML_VendoredAssetsOnly pins the dependency-vendoring contract of
// the dashboard UI: every external script must be served same-origin from the
// embedded assets directory, never fetched from a public CDN at page load.
// Chart.js is loaded on demand (first latency sample), so its URL lives in the
// ensureChart loader; tailwind's runtime stays a static script tag.
func TestIndexHTML_VendoredAssetsOnly(t *testing.T) {
	t.Parallel()
	if bytes.Contains(indexHTML, []byte("https://cdn.")) {
		t.Error("index.html references a CDN URL; all third-party assets must be vendored under assets/")
	}
	if n := bytes.Count(indexHTML, []byte(`src="/assets/`)); n != 1 {
		t.Errorf("index.html has %d static /assets/ script tags, want 1 (tailwind)", n)
	}
	if !bytes.Contains(indexHTML, []byte("'/assets/chart-4.5.1.min.js'")) {
		t.Error("index.html does not reference the vendored Chart.js in ensureChart")
	}
	if !bytes.Contains(indexHTML, []byte("/assets/tailwind-3.4.17.js")) {
		t.Error("index.html does not reference the vendored Tailwind runtime")
	}
}

func TestAppendLog_Overflow(t *testing.T) {
	t.Parallel()
	app := &App{}
	for i := 0; i < maxLogLines+100; i++ {
		app.appendLog("line")
	}
	app.migrationMutex.Lock()
	count := len(app.migrationOutput)
	app.migrationMutex.Unlock()
	if count > maxLogLines {
		t.Fatalf("expected log capped at %d, got %d", maxLogLines, count)
	}
}

func TestAppendLog_TruncatesLongLines(t *testing.T) {
	t.Parallel()
	app := &App{}
	app.appendLog(strings.Repeat("x", maxLogLineSize+100))
	app.migrationMutex.Lock()
	got := app.migrationOutput[0]
	app.migrationMutex.Unlock()
	if len(got) > maxLogLineSize+len(" ... [truncated]") {
		t.Fatalf("log line was not truncated, length=%d", len(got))
	}
	if !strings.HasSuffix(got, " ... [truncated]") {
		t.Fatalf("truncated log line missing suffix: %q", got)
	}
}

func TestAppendLog_TruncatesAtUTF8Boundary(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"\u00e9", "\u754c", "\U0001f600"} {
		for remaining := 1; remaining < len(text); remaining++ {
			prefix := strings.Repeat("x", maxLogLineSize-remaining)
			app := &App{}
			app.appendLog(prefix + text + "tail")
			if got, want := app.migrationOutput[0], prefix+" ... [truncated]"; got != want {
				t.Errorf("rune %q with %d bytes remaining: suffix = %q, want truncation marker", text, remaining, got[len(prefix):])
			}
		}
	}
	prefix := strings.Repeat("x", maxLogLineSize-len("\u00e9")) + "\u00e9"
	for _, tail := range []string{"", "tail"} {
		app := &App{}
		app.appendLog(prefix + tail)
		want := prefix
		if tail != "" {
			want += " ... [truncated]"
		}
		if got := app.migrationOutput[0]; got != want {
			t.Errorf("complete rune at boundary with tail %q was not preserved", tail)
		}
	}
}

func TestAddPing_Overflow(t *testing.T) {
	t.Parallel()
	app := &App{}
	for i := 0; i < maxPingLines+100; i++ {
		app.addPing(1.0, "")
	}
	app.loadgenMutex.Lock()
	count := len(app.pingLog)
	app.loadgenMutex.Unlock()
	if count > maxPingLines {
		t.Fatalf("expected pings capped at %d, got %d", maxPingLines, count)
	}
}

func TestHandleHealthz(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	handleHealthz(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %v", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("expected Content-Type: text/plain; charset=utf-8, got %q", ct)
	}
	if body := w.Body.String(); body != "ok\n" {
		t.Fatalf("expected body %q, got %q", "ok\n", body)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", cc, "no-store")
	}
}

func TestHandleHealthz_HEAD(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequest(http.MethodHead, "/healthz", nil)
	w := httptest.NewRecorder()
	handleHealthz(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for HEAD, got %v", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("expected Content-Type: text/plain; charset=utf-8, got %q", ct)
	}
}

func TestRecordHTTPRequestNegativeDuration(t *testing.T) {
	before := dashboardHTTPRequestDurationMSTotal.Value()
	recordHTTPRequest(http.StatusOK, -time.Second)
	if got := dashboardHTTPRequestDurationMSTotal.Value(); got != before {
		t.Fatalf("duration total = %d, want unchanged %d after negative duration", got, before)
	}
}

func TestServeDashboardMetrics(t *testing.T) {
	app := &App{}
	recordHTTPRequest(http.StatusServiceUnavailable, 6*time.Second)
	recordMigrationDuration(45*time.Second, "success")

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	app.newMux(false).ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %v", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("expected text/plain Content-Type, got %q", ct)
	}
	body := w.Body.String()
	for _, want := range []string{
		"# TYPE dashboard_http_requests_total counter",
		`dashboard_http_responses_total{status_class="5xx"}`,
		`dashboard_migration_results_total{outcome="success"}`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, body)
		}
	}
}

func TestHandleStatus_HEAD(t *testing.T) {
	t.Parallel()
	app := &App{}
	req := httptest.NewRequest(http.MethodHead, "/api/status", nil)
	w := httptest.NewRecorder()
	app.handleStatus(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for HEAD, got %v", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("expected Content-Type: application/json, got %q", ct)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", cc, "no-store")
	}
}

func TestRecoverMiddleware(t *testing.T) {
	t.Parallel()
	panicking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("test panic")
	})
	handler := recoverMiddleware(panicking)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %v", w.Code)
	}
}

func TestRequestLogger(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	handler := requestLogger(inner)
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %v", w.Code)
	}
}

func TestCSRFCheck_BlocksCrossOrigin(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := csrfCheck(inner)

	for _, path := range []string{"/api", "/api/migrate"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Host = "dashboard.local:8080"
		req.Header.Set("Origin", "https://evil.com")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s: expected 403 for cross-origin POST, got %v", path, w.Code)
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("%s: expected JSON Content-Type for API CSRF rejection, got %q", path, ct)
		}
	}
}

func TestCSRFCheck_AllowsSameOrigin(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := csrfCheck(inner)

	req := httptest.NewRequest(http.MethodPost, "/api/migrate", nil)
	req.Host = "dashboard.local:8080"
	req.Header.Set("Origin", "http://dashboard.local:8080")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for same-origin POST, got %v", w.Code)
	}
}

func TestCSRFCheck_AllowsNoOrigin(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := csrfCheck(inner)

	// POST without Origin header (curl, scripts) should be allowed.
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for POST without Origin, got %v", w.Code)
	}
}

func TestCSRFCheck_SkipsSafeMethods(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := csrfCheck(inner)

	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		req := httptest.NewRequest(method, "/api/status", nil)
		req.Host = "dashboard.local:8080"
		req.Header.Set("Origin", "https://evil.com")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("%s with cross-origin: expected 200, got %v", method, w.Code)
		}
	}
}

func TestCSRFCheck_RejectsMalformedOrigin(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := csrfCheck(inner)

	req := httptest.NewRequest(http.MethodPost, "/api/migrate", nil)
	req.Host = "dashboard.local:8080"
	req.Header.Set("Origin", "://not-a-url")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for malformed Origin, got %v", w.Code)
	}
}

func TestCSRFCheck_BlocksCrossOriginReferer(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := csrfCheck(inner)

	// POST without Origin but with cross-origin Referer should be rejected.
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", nil)
	req.Host = "dashboard.local:8080"
	req.Header.Set("Referer", "https://evil.com/attack")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin Referer, got %v", w.Code)
	}
}

func TestCSRFCheck_AllowsSameOriginReferer(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := csrfCheck(inner)

	// POST without Origin but with same-origin Referer should be allowed.
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", nil)
	req.Host = "dashboard.local:8080"
	req.Header.Set("Referer", "http://dashboard.local:8080/")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for same-origin Referer, got %v", w.Code)
	}
}

func TestCSRFCheck_BlocksCrossSiteSecFetchSite(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := csrfCheck(inner)

	// Sec-Fetch-Site is browser-set and unforgeable from script, so it wins
	// even when Origin/Referer look same-origin (e.g. a spoofed header from
	// a non-browser is not the threat; a compromised sibling origin is).
	// "same-site" must also be rejected: it still permits sibling-subdomain
	// attacks. Only "same-origin" and "none" prove our exact origin.
	for _, sfs := range []string{"cross-site", "cross-origin", "same-site"} {
		req := httptest.NewRequest(http.MethodPost, "/api/migrate", nil)
		req.Host = "dashboard.local:8080"
		req.Header.Set("Origin", "http://dashboard.local:8080")
		req.Header.Set("Sec-Fetch-Site", sfs)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("Sec-Fetch-Site %q with matching Origin: expected 403, got %v", sfs, w.Code)
		}
	}
}

func TestCSRFCheck_AllowsSameOriginAndNoneSecFetchSite(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := csrfCheck(inner)

	for _, sfs := range []string{"same-origin", "none"} {
		req := httptest.NewRequest(http.MethodPost, "/api/migrate", nil)
		req.Host = "dashboard.local:8080"
		req.Header.Set("Origin", "http://dashboard.local:8080")
		req.Header.Set("Sec-Fetch-Site", sfs)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("Sec-Fetch-Site %q with matching Origin: expected 200, got %v", sfs, w.Code)
		}
	}
}

func TestPingRegex(t *testing.T) {
	t.Parallel()
	tests := []struct {
		line    string
		wantLat string
	}{
		{"64 bytes from 10.0.0.1: icmp_seq=1 ttl=64 time=0.123 ms", "0.123"},
		{"64 bytes from 10.0.0.1: icmp_seq=2 ttl=64 time=42.5 ms", "42.5"},
		{"64 bytes from 10.0.0.1: icmp_seq=3 ttl=64 time=1000 ms", "1000"},
		{"64 bytes from 10.0.0.1: icmp_seq=1 ttl=64 time=1.2.3 ms", ""},
		{"64 bytes from 10.0.0.1: icmp_seq=1 ttl=64 time=.5 ms", ""},
		{"Request timeout for icmp_seq 0", ""},
		{"PING 10.0.0.1 (10.0.0.1) 56(84) bytes of data.", ""},
	}
	for _, tt := range tests {
		matches := pingRe.FindStringSubmatch(tt.line)
		if tt.wantLat == "" {
			if len(matches) > 1 {
				t.Errorf("line %q: expected no match, got %q", tt.line, matches[1])
			}
		} else {
			if len(matches) < 2 || matches[1] != tt.wantLat {
				t.Errorf("line %q: expected lat %q, got matches %v", tt.line, tt.wantLat, matches)
			}
		}
	}
}

func TestHandleMigrate_SharedStorageFlag(t *testing.T) {
	t.Parallel()
	fake := dummyOrchestrator(t)
	app := &App{orch: fake}
	t.Cleanup(func() {
		app.migrationMutex.Lock()
		if app.migrationCancel != nil {
			app.migrationCancel()
		}
		app.migrationMutex.Unlock()
	})
	form := validMigrateForm()
	form.Set("shared_storage", "true")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 with shared_storage=true, got %v", w.Code)
	}
	waitMigrationDone(t, app, 5*time.Second)
	if got := fake.LastRequest(); !got.SharedStorage {
		t.Fatalf("SharedStorage = false, want true")
	}
}

func TestHandleMigrate_InvalidSharedStorage(t *testing.T) {
	t.Parallel()
	app := &App{}
	form := validMigrateForm()
	form.Set("shared_storage", "yes")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for shared_storage=yes, got %v", w.Code)
	}
}

func TestHandleMigrate_RejectsJSONContentType(t *testing.T) {
	t.Parallel()
	app := &App{}
	body := `{"source_node":"node1"}`
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for JSON content type, got %v", w.Code)
	}
}

func TestHandleMigrate_RejectsMissingContentTypeWithBody(t *testing.T) {
	t.Parallel()
	app := &App{}
	form := validMigrateForm()
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for missing content type, got %v", w.Code)
	}
}

func TestHandleMigrate_RejectsUnknownFormField(t *testing.T) {
	t.Parallel()
	app := &App{}
	form := validMigrateForm()
	form.Set("qmp_soruce", "/run/vc/vm/typo/qmp.sock")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown form field, got %v", w.Code)
	}
	if !strings.Contains(w.Body.String(), "qmp_soruce") {
		t.Fatalf("expected response to mention unknown field, got %s", w.Body.String())
	}
}

func TestHandlePingStart_RejectsUnknownFormField(t *testing.T) {
	t.Parallel()
	app := &App{}
	form := url.Values{}
	form.Set("target", "192.0.2.1")
	form.Set("taget", "192.0.2.1")
	req := httptest.NewRequest(http.MethodPost, "/api/ping", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handlePingStart(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown form field, got %v", w.Code)
	}
	if !strings.Contains(w.Body.String(), "taget") {
		t.Fatalf("expected response to mention unknown field, got %s", w.Body.String())
	}
}

func TestRejectUnknownPostFormFields_DeterministicResponse(t *testing.T) {
	t.Parallel()
	app := &App{}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"migrate", app.handleMigrate},
		{"ping", app.handlePingStart},
		{"http", app.handleHTTPStart},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, body := range []string{
				"target=192.0.2.1&zzz=1&aaa=2",
				"aaa=2&zzz=1&target=192.0.2.1",
				"zzz=1&target=192.0.2.1&aaa=2",
				"zzz=1&=2&aaa=3",
				"aaa=3&=2&zzz=1",
			} {
				for range 32 {
					req := httptest.NewRequest(http.MethodPost, "/api/"+tc.name, strings.NewReader(body))
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					w := httptest.NewRecorder()
					tc.handler(w, req)
					if w.Code != http.StatusBadRequest {
						t.Fatalf("body %q: status = %d, want 400", body, w.Code)
					}
					want := "{\"error\":\"Unknown form field: aaa\"}\n"
					if strings.Contains(body, "&=") {
						want = "{\"error\":\"Unknown form field: \"}\n"
					}
					if got := w.Body.String(); got != want {
						t.Fatalf("body %q: response = %q, want %q", body, got, want)
					}
				}
			}
		})
	}
}

func TestHandleMigrate_RejectsQueryParams(t *testing.T) {
	t.Parallel()
	app := &App{}
	// Every migrate field lives in the body: a query parameter is rejected,
	// not silently ignored or merged. ParseForm puts query values first in
	// r.Form, so accepting one would shadow the body value of the same name.
	tests := []struct {
		name string
		url  string
		body string // empty means a valid migrate form body
	}{
		{"fields in query only", "/api/migrate?source_node=node1&dest_node=node2&qmp_source=s&qmp_dest=d&dest_ip=10.0.0.2&vm_ip=10.244.1.5&tap=tap0&image=img", ""},
		{"unknown query param on valid body", "/api/migrate?bogus=1", ""},
		{"query shadows body image", "/api/migrate?image=evil", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			form := validMigrateForm()
			if tt.body == "" && strings.Contains(tt.url, "source_node=") {
				form = url.Values{}
			}
			req := httptest.NewRequest(http.MethodPost, tt.url, strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			app.handleMigrate(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for query-carried migrate field, got %v (body=%s)", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "Unknown form field") {
				t.Fatalf("expected error to name the query field, got %s", w.Body.String())
			}
		})
	}
}

func TestHandleMigrate_MissingImageIs400Not403(t *testing.T) {
	t.Parallel()
	// A missing required field is malformed (400, like every other required
	// field); only a supplied-but-disallowed image is forbidden (403).
	app := &App{allowedImage: "localhost/katamaran:dev"}
	form := validMigrateForm()
	form.Del("image")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing image, got %v (body=%s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "image") {
		t.Fatalf("expected error to mention image, got %s", w.Body.String())
	}
}

func TestHandleStatus_LoadgenRunning(t *testing.T) {
	t.Parallel()
	app := &App{}
	app.loadgenMutex.Lock()
	app.loadgenRunning = true
	app.loadgenType = "ping"
	app.loadgenMutex.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	w := httptest.NewRecorder()
	app.handleStatus(w, req)

	var status StatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatalf("failed to unmarshal status: %v", err)
	}
	if !status.LoadgenRunning {
		t.Fatal("expected loadgen_running=true")
	}
	if status.LoadgenType != "ping" {
		t.Errorf("loadgen_type = %q, want %q", status.LoadgenType, "ping")
	}
}

func TestValidRequestID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		id   string
		want bool
	}{
		{"abc-123", true},
		{"a", true},
		{strings.Repeat("x", 128), true},
		{"", false},
		{strings.Repeat("x", 129), false},
		{"has\nnewline", false},
		{"has\ttab", false},
		{"has\x00null", false},
		{"has\x7fDEL", false},
	}
	for _, tt := range tests {
		if got := validRequestID(tt.id); got != tt.want {
			t.Errorf("validRequestID(%q) = %v, want %v", tt.id, got, tt.want)
		}
	}
}

func TestResponseWriter_CapturesBytes(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("hello"))
		w.Write([]byte(" world"))
	})
	handler := requestLogger(inner)
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Body.String() != "hello world" {
		t.Fatalf("expected body %q, got %q", "hello world", w.Body.String())
	}
}

func TestRecoverMiddleware_APIPanic(t *testing.T) {
	t.Parallel()
	panicking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("api panic")
	})
	handler := recoverMiddleware(panicking)
	for _, path := range []string{"/api", "/api/status"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("%s: expected 500, got %v", path, w.Code)
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("%s: expected JSON Content-Type for API panic, got %q", path, ct)
		}
	}
}

func TestCSRFCheck_NonAPIPath(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := csrfCheck(inner)
	req := httptest.NewRequest(http.MethodPost, "/non-api", nil)
	req.Host = "dashboard.local:8080"
	req.Header.Set("Origin", "https://evil.com")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin POST on non-API path, got %v", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); strings.Contains(ct, "json") {
		t.Fatalf("non-API CSRF rejection should use plain text, got Content-Type %q", ct)
	}
}

// TestEmptyListsAreArraysNotNull pins the empty-result shape of every list
// this API serves. A JSON null in place of [] breaks clients that iterate
// the field directly, so /api/history and /api/status must agree with
// /api/status's logs and pings, which already answer [].
func TestEmptyListsAreArraysNotNull(t *testing.T) {
	t.Parallel()
	app := &App{discoverer: &stubDiscoverer{}}
	mux := app.newMux(false)

	for _, path := range []string{"/api/history", "/api/status", "/api/pods", "/api/nodes"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("expected 200, got %v (body=%s)", w.Code, w.Body.String())
			}
			if path == "/api/history" || path == "/api/pods" || path == "/api/nodes" {
				if got := strings.TrimSpace(w.Body.String()); got != "[]" {
					t.Fatalf("%s: body = %s, want []", path, got)
				}
				return
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
				t.Fatalf("failed to unmarshal response: %v; body=%s", err, w.Body.String())
			}
			for _, key := range []string{"logs", "pings", "history"} {
				raw, ok := fields[key]
				if !ok {
					continue
				}
				if string(raw) != "[]" {
					t.Fatalf("%s: field %q = %s, want []", path, key, raw)
				}
			}
		})
	}
}

// TestHandleHistory_NewestFirst pins the /api/history contract: completed
// migrations are returned newest-first, with the JSON content type and
// no-store cache policy the history panel relies on to always show fresh
// results.
func TestHandleHistory_NewestFirst(t *testing.T) {
	t.Parallel()
	app := &App{}

	app.migrationMutex.Lock()
	app.migrationID = "mig-first"
	app.migrationMutex.Unlock()
	app.setMigrationResult("success", "")

	app.migrationMutex.Lock()
	app.migrationID = "mig-second"
	app.migrationMutex.Unlock()
	app.setMigrationResult("error", "boom")

	req := httptest.NewRequest(http.MethodGet, "/api/history", nil)
	w := httptest.NewRecorder()
	app.handleHistory(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %v", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json prefix", ct)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", cc, "no-store")
	}

	var hist []MigrationHistoryEntry
	if err := json.Unmarshal(w.Body.Bytes(), &hist); err != nil {
		t.Fatalf("failed to unmarshal history: %v; body=%s", err, w.Body.String())
	}
	if len(hist) != 2 {
		t.Fatalf("history length = %d, want 2: %+v", len(hist), hist)
	}
	if hist[0].MigrationID != "mig-second" || hist[0].Result != "error" || hist[0].Error != "boom" {
		t.Fatalf("newest entry = %+v, want mig-second/error with boom", hist[0])
	}
	if hist[1].MigrationID != "mig-first" || hist[1].Result != "success" {
		t.Fatalf("oldest entry = %+v, want mig-first/success", hist[1])
	}
}

// TestHandleHistory_CappedAtMaxHistoryEntries pins the retention bound on
// setMigrationResult's history append: the dashboard is a long-lived
// process and an unbounded history slice would leak one entry per
// migration for its lifetime. Oldest entries are dropped, newest kept.
func TestHandleHistory_CappedAtMaxHistoryEntries(t *testing.T) {
	t.Parallel()
	app := &App{}
	for i := 0; i < maxHistoryEntries+5; i++ {
		app.migrationMutex.Lock()
		app.migrationID = fmt.Sprintf("mig-%03d", i)
		app.migrationMutex.Unlock()
		app.setMigrationResult("success", "")
	}

	req := httptest.NewRequest(http.MethodGet, "/api/history", nil)
	w := httptest.NewRecorder()
	app.handleHistory(w, req)

	var hist []MigrationHistoryEntry
	if err := json.Unmarshal(w.Body.Bytes(), &hist); err != nil {
		t.Fatalf("failed to unmarshal history: %v", err)
	}
	if len(hist) > maxHistoryEntries {
		t.Fatalf("history length = %d, want at most %d", len(hist), maxHistoryEntries)
	}
	wantNewest := fmt.Sprintf("mig-%03d", maxHistoryEntries+4)
	if hist[0].MigrationID != wantNewest {
		t.Fatalf("newest entry = %q, want %q (oldest must be dropped)", hist[0].MigrationID, wantNewest)
	}
}

func TestSetMigrationResult(t *testing.T) {
	t.Parallel()
	app := &App{}

	app.setMigrationResult("success", "")
	app.migrationMutex.Lock()
	if app.lastMigrationResult != "success" {
		t.Errorf("lastMigrationResult = %q, want %q", app.lastMigrationResult, "success")
	}
	if app.migrationsSucceeded != 1 {
		t.Errorf("migrationsSucceeded = %d, want 1", app.migrationsSucceeded)
	}
	if app.migrationsFailed != 0 {
		t.Errorf("migrationsFailed = %d, want 0", app.migrationsFailed)
	}
	app.migrationMutex.Unlock()

	app.setMigrationResult("error", "something broke")
	app.migrationMutex.Lock()
	if app.lastMigrationResult != "error" {
		t.Errorf("lastMigrationResult = %q, want %q", app.lastMigrationResult, "error")
	}
	if app.lastMigrationError != "something broke" {
		t.Errorf("lastMigrationError = %q, want %q", app.lastMigrationError, "something broke")
	}
	if app.migrationsFailed != 1 {
		t.Errorf("migrationsFailed = %d, want 1", app.migrationsFailed)
	}
	if app.migrationsSucceeded != 1 {
		t.Errorf("migrationsSucceeded should still be 1, got %d", app.migrationsSucceeded)
	}
	app.migrationMutex.Unlock()
}

// TestSetMigrationResult_HistoryTimes pins the history entry's time contract:
// StartedAt/CompletedAt are RFC3339 UTC instants with CompletedAt not before
// StartedAt, and DurationMS reflects the elapsed interval (non-negative,
// matching the injected start offset) even when migrationStart carries no
// monotonic clock reading, the degraded representation a restart or
// deserialization would produce.
func TestSetMigrationResult_HistoryTimes(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]time.Time{
		"monotonic": time.Now().Add(-1500 * time.Millisecond),
		"stripped":  time.Now().UTC().Add(-1500 * time.Millisecond),
	} {
		t.Run(name, func(t *testing.T) {
			app := &App{}
			app.migrationStart = start
			app.setMigrationResult("success", "")

			app.migrationMutex.Lock()
			entry := app.migrationHistory[len(app.migrationHistory)-1]
			app.migrationMutex.Unlock()

			startedAt, err := time.Parse(time.RFC3339, entry.StartedAt)
			if err != nil {
				t.Fatalf("StartedAt %q is not RFC3339: %v", entry.StartedAt, err)
			}
			completedAt, err := time.Parse(time.RFC3339, entry.CompletedAt)
			if err != nil {
				t.Fatalf("CompletedAt %q is not RFC3339: %v", entry.CompletedAt, err)
			}
			if startedAt.Location() != time.UTC {
				t.Errorf("StartedAt %q is not UTC", entry.StartedAt)
			}
			if completedAt.Location() != time.UTC {
				t.Errorf("CompletedAt %q is not UTC", entry.CompletedAt)
			}
			if completedAt.Before(startedAt) {
				t.Errorf("CompletedAt %s before StartedAt %s", entry.CompletedAt, entry.StartedAt)
			}
			if entry.DurationMS < 0 {
				t.Errorf("DurationMS = %d, want non-negative", entry.DurationMS)
			}
			// Elapsed real time between the injected start and now is at
			// least the 1500ms offset; allow scheduler slack above it.
			sinceStart := time.Since(start).Milliseconds()
			if entry.DurationMS < sinceStart-100 || entry.DurationMS > sinceStart+100 {
				t.Errorf("DurationMS = %d, want within 100ms of elapsed %d", entry.DurationMS, sinceStart)
			}
			// The stamps must carry sub-second precision: a consumer
			// recomputing the interval from them has to land on DurationMS,
			// not up to a second away from it. A 1ms slack covers the
			// monotonic-vs-wall arithmetic between the two measurements.
			if got := completedAt.Sub(startedAt).Milliseconds(); got-entry.DurationMS > 1 || entry.DurationMS-got > 1 {
				t.Errorf("CompletedAt-StartedAt = %dms, want within 1ms of DurationMS = %d", got, entry.DurationMS)
			}
		})
	}
}

func TestHandleReadyz_WithScript(t *testing.T) {
	t.Parallel()
	app := &App{orch: dummyOrchestrator(t)}
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	w := httptest.NewRecorder()
	app.handleReadyz(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 with orchestrator wired, got %v", w.Code)
	}
	if body := w.Body.String(); body != "ok\n" {
		t.Fatalf("expected body %q, got %q", "ok\n", body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want %q", ct, "text/plain; charset=utf-8")
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", cc, "no-store")
	}
}

func TestHandleReadyz_NoScript(t *testing.T) {
	t.Parallel()
	// No orchestrator wired: readyz must report 503, in the shared
	// {"error": ...} JSON envelope (application/json + no-store), same
	// as mgr's /readyz and every other dashboard error. The 200 body
	// stays plain "ok" for kubelet probes.
	app := &App{}
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	w := httptest.NewRecorder()
	app.handleReadyz(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when no orchestrator wired, got %v", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json (body=%s)", ct, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not the JSON error envelope: %v (body=%s)", err, w.Body.String())
	}
	if body["error"] != "not ready" {
		t.Fatalf("error = %q, want %q", body["error"], "not ready")
	}
}

func TestHandleReadyz_ApiserverUnreachable(t *testing.T) {
	t.Parallel()
	// Orchestrator wired but the discoverer's apiserver list fails:
	// readyz must report 503 (dependency-aware readiness, not just
	// wiredness), while /healthz stays 200 so kubelet does not restart
	// the pod for an apiserver outage it cannot fix. The 503 carries
	// the one generic JSON envelope ("not ready", same body as every
	// other readyz cause; see readiness_envelope_test.go), not the raw
	// apiserver error text (which stays in the log).
	app := &App{orch: dummyOrchestrator(t), discoverer: &stubDiscoverer{nodesErr: errors.New("apiserver unreachable")}}
	w := httptest.NewRecorder()
	app.handleReadyz(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when apiserver unreachable, got %v", w.Code)
	}
	if strings.Contains(w.Body.String(), "apiserver unreachable") {
		t.Fatalf("readyz leaked raw dependency error: %s", w.Body.String())
	}
	var rbody map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &rbody); err != nil || rbody["error"] != "not ready" {
		t.Fatalf("readyz body = %q, want JSON error %q", w.Body.String(), "not ready")
	}
	w = httptest.NewRecorder()
	handleHealthz(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 from /healthz during apiserver outage, got %v", w.Code)
	}
}

func TestHandleMigrateStop_WithRunningMigration(t *testing.T) {
	t.Parallel()
	app := &App{orch: slowOrchestrator(t)}
	form := validMigrateForm()
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start migration: expected 202, got %v", w.Code)
	}

	stopReq := httptest.NewRequest(http.MethodPost, "/api/migrate/stop", nil)
	stopW := httptest.NewRecorder()
	app.handleMigrateStop(stopW, stopReq)
	if stopW.Code != http.StatusOK {
		t.Fatalf("expected 200, got %v", stopW.Code)
	}
	var resp map[string]any
	if err := json.Unmarshal(stopW.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp["stopped"] != true {
		t.Errorf("stopped = %v, want true", resp["stopped"])
	}
	waitMigrationDone(t, app, 5*time.Second)
}

// waitForOrchMigrationID polls until the running migration's orchestrator
// handle has been recorded, closing the startup race between handleMigrate's
// 202 and runOrchestrator's post-Apply bookkeeping.
func waitForOrchMigrationID(t *testing.T, app *App) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		app.migrationMutex.Lock()
		set := app.orchMigrationID != ""
		app.migrationMutex.Unlock()
		if set {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("orchestrator migration ID was never recorded")
}

// TestHandleMigrateStop_CallsOrchestratorStop pins the contract that the
// stop endpoint reaches Orchestrator.Stop with the Apply-returned ID. The
// native orchestrator's poll/tail goroutines ignore the dashboard-side
// context, so without that call a stop request would silently leave the
// Kubernetes migration Jobs running to their natural end.
func TestHandleMigrateStop_CallsOrchestratorStop(t *testing.T) {
	t.Parallel()
	orch := slowOrchestrator(t)
	app := &App{orch: orch}
	form := validMigrateForm()
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start migration: expected 202, got %v", w.Code)
	}
	waitForOrchMigrationID(t, app)

	stopReq := httptest.NewRequest(http.MethodPost, "/api/migrate/stop", nil)
	stopW := httptest.NewRecorder()
	app.handleMigrateStop(stopW, stopReq)
	if stopW.Code != http.StatusOK {
		t.Fatalf("expected 200, got %v", stopW.Code)
	}
	if got := orch.StopCalls(); got != 1 {
		t.Fatalf("Orchestrator.Stop calls = %d, want 1", got)
	}
	waitMigrationDone(t, app, 5*time.Second)

	// A second stop after completion targets nothing: no further Stop call.
	stopW2 := httptest.NewRecorder()
	app.handleMigrateStop(stopW2, stopReq)
	if got := orch.StopCalls(); got != 1 {
		t.Fatalf("Orchestrator.Stop calls after completion = %d, want still 1", got)
	}
}

func TestGenerateID(t *testing.T) {
	t.Parallel()
	id := generateID()
	if len(id) != 16 {
		t.Fatalf("expected 16-char hex ID, got %d chars: %q", len(id), id)
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			t.Fatalf("expected lowercase hex, got char %q in %q", string(c), id)
		}
	}

	id2 := generateID()
	if id == id2 {
		t.Fatalf("expected unique IDs, got %q twice", id)
	}
}

func TestRequestIDFromContext(t *testing.T) {
	t.Parallel()
	if got := requestIDFromContext(context.Background()); got != "" {
		t.Fatalf("expected empty string from empty context, got %q", got)
	}

	ctx := context.WithValue(context.Background(), requestIDKey, "test-id-123")
	if got := requestIDFromContext(ctx); got != "test-id-123" {
		t.Fatalf("expected %q, got %q", "test-id-123", got)
	}
}

func TestHandleMigrate_BodyTooLarge(t *testing.T) {
	t.Parallel()
	app := &App{}
	largeBody := strings.Repeat("x="+strings.Repeat("y", 1024)+"&", 1100)
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(largeBody))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized body, got %v", w.Code)
	}
}

func TestRunCommand_ScriptFailure(t *testing.T) {
	t.Parallel()
	app := &App{orch: failingOrchestrator(t)}
	form := validMigrateForm()
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %v", w.Code)
	}

	waitMigrationDone(t, app, 5*time.Second)

	app.migrationMutex.Lock()
	result := app.lastMigrationResult
	errMsg := app.lastMigrationError
	failed := app.migrationsFailed
	app.migrationMutex.Unlock()

	if result != "error" {
		t.Fatalf("expected lastMigrationResult='error', got %q", result)
	}
	if errMsg == "" {
		t.Fatal("expected non-empty lastMigrationError")
	}
	if !strings.Contains(errMsg, "synthetic failure") {
		t.Fatalf("expected error to contain orchestrator failure, got %q", errMsg)
	}
	if failed != 1 {
		t.Fatalf("expected migrationsFailed=1, got %d", failed)
	}
}

func TestPodsAndNodesEndpoints(t *testing.T) {
	t.Parallel()
	app := &App{discoverer: &stubDiscoverer{
		pods:  []orchestrator.PodInfo{{Namespace: "default", Name: "vm-a", Node: "n1", PodIP: "10.0.0.5"}},
		nodes: []orchestrator.NodeInfo{{Name: "n1", InternalIP: "192.168.1.10"}},
	}}
	mux := app.newMux(false)

	tests := []struct {
		name string
		path string
	}{
		{"pods", "/api/pods"},
		{"nodes", "/api/nodes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
			}
			if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type = %q, want application/json prefix", ct)
			}
			var arr []map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &arr); err != nil {
				t.Fatalf("decode JSON array: %v; body=%s", err, w.Body.String())
			}
			if len(arr) == 0 {
				t.Fatalf("expected non-empty array, got %v", arr)
			}
			switch tt.path {
			case "/api/pods":
				if arr[0]["namespace"] != "default" || arr[0]["name"] != "vm-a" || arr[0]["node"] != "n1" || arr[0]["pod_ip"] != "10.0.0.5" {
					t.Fatalf("pod payload = %v, want default/vm-a on n1 with pod_ip 10.0.0.5", arr[0])
				}
			case "/api/nodes":
				if arr[0]["name"] != "n1" || arr[0]["internal_ip"] != "192.168.1.10" {
					t.Fatalf("node payload = %v, want n1 with internal_ip 192.168.1.10", arr[0])
				}
			}
		})
	}
}

// TestPodsAndNodesEndpoints_ErrorPaths pins the /api/pods and /api/nodes
// status contracts for failures: a missing discoverer is a 503 (not wired,
// same as readyz), while a discoverer that errors is a 502 (upstream
// apiserver problem), never a 200 with an empty body, which the UI would
// render as "no VMs/nodes" instead of an error.
func TestPodsAndNodesEndpoints_ErrorPaths(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		app  *App
		path string
		want int
	}{
		{"pods no discoverer", &App{}, "/api/pods", http.StatusServiceUnavailable},
		{"nodes no discoverer", &App{}, "/api/nodes", http.StatusServiceUnavailable},
		{"pods list error", &App{discoverer: &stubDiscoverer{podsErr: errors.New("apiserver unreachable")}}, "/api/pods", http.StatusBadGateway},
		{"nodes list error", &App{discoverer: &stubDiscoverer{nodesErr: errors.New("apiserver unreachable")}}, "/api/nodes", http.StatusBadGateway},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			w := httptest.NewRecorder()
			tt.app.newMux(false).ServeHTTP(w, req)
			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d; body=%s", w.Code, tt.want, w.Body.String())
			}
			var resp map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode JSON error body: %v; body=%s", err, w.Body.String())
			}
			if resp["error"] == "" {
				t.Fatal("expected non-empty error message")
			}
		})
	}
}

func TestRunCommand_ScriptSuccess(t *testing.T) {
	t.Parallel()
	app := &App{orch: dummyOrchestrator(t)}
	form := validMigrateForm()
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %v", w.Code)
	}

	waitMigrationDone(t, app, 5*time.Second)

	app.migrationMutex.Lock()
	result := app.lastMigrationResult
	succeeded := app.migrationsSucceeded
	isMigrating := app.isMigrating
	app.migrationMutex.Unlock()

	if result != "success" {
		t.Fatalf("expected lastMigrationResult='success', got %q", result)
	}
	if succeeded != 1 {
		t.Fatalf("expected migrationsSucceeded=1, got %d", succeeded)
	}
	if isMigrating {
		t.Fatal("expected isMigrating=false after completion")
	}
}

func TestMigrateHandler_PodPickerMode(t *testing.T) {
	// Inject a fake Discoverer instead of stubbing kubectl on PATH:
	// the dashboard no longer shells out, so the resolver path runs
	// through orchestrator.Discoverer directly.
	disc := &stubDiscoverer{
		pods:  []orchestrator.PodInfo{{Namespace: "default", Name: "vm-a", Node: "src-node", PodIP: "10.0.0.5"}},
		nodes: []orchestrator.NodeInfo{{Name: "dst-node", InternalIP: "192.168.1.20"}},
	}
	fake := dummyOrchestrator(t)
	app := &App{orch: fake, discoverer: disc}
	t.Cleanup(func() {
		app.migrationMutex.Lock()
		if app.migrationCancel != nil {
			app.migrationCancel()
		}
		app.migrationMutex.Unlock()
	})

	form := url.Values{}
	form.Set("source_pod_namespace", "default")
	form.Set("source_pod_name", "vm-a")
	form.Set("dest_node", "dst-node")
	form.Set("image", "katamaran:dev")

	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %v: %s", w.Code, w.Body.String())
	}

	waitMigrationDone(t, app, 5*time.Second)

	got := fake.LastRequest()
	if got.SourcePod == nil || got.SourcePod.Namespace != "default" || got.SourcePod.Name != "vm-a" {
		t.Errorf("Request.SourcePod = %+v, want default/vm-a", got.SourcePod)
	}
	if got.SourceNode != "src-node" {
		t.Errorf("Request.SourceNode = %q, want src-node (resolved via kubectl)", got.SourceNode)
	}
	if got.DestNode != "dst-node" {
		t.Errorf("Request.DestNode = %q, want dst-node", got.DestNode)
	}
	if got.DestIP != "192.168.1.20" {
		t.Errorf("Request.DestIP = %q, want 192.168.1.20 (resolved via kubectl)", got.DestIP)
	}
	if got.Image != "katamaran:dev" {
		t.Errorf("Request.Image = %q, want katamaran:dev", got.Image)
	}
}

func TestMigrateHandler_PodPickerSameNodeRejected(t *testing.T) {
	// Source pod resolves to the same node as dest, so it must 400.
	disc := &stubDiscoverer{
		pods:  []orchestrator.PodInfo{{Namespace: "default", Name: "vm-a", Node: "same-node", PodIP: "10.0.0.5"}},
		nodes: []orchestrator.NodeInfo{{Name: "same-node", InternalIP: "10.0.0.1"}},
	}
	app := &App{orch: dummyOrchestrator(t), discoverer: disc}
	form := url.Values{}
	form.Set("source_pod_namespace", "default")
	form.Set("source_pod_name", "vm-a")
	form.Set("dest_node", "same-node")
	form.Set("image", "katamaran:dev")

	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when source==dest, got %v: %s", w.Code, w.Body.String())
	}
}

// NFD manual destNode spelling of the NFC apiserver source node must
// also 400 (form encoding preserves the combining mark).
func TestMigrateHandler_PodPickerSameNodeNFDRejected(t *testing.T) {
	disc := &stubDiscoverer{
		pods:  []orchestrator.PodInfo{{Namespace: "default", Name: "vm-a", Node: "caf\u00e9-node", PodIP: "10.0.0.5"}},
		nodes: []orchestrator.NodeInfo{{Name: "caf\u00e9-node", InternalIP: "10.0.0.1"}},
	}
	app := &App{orch: dummyOrchestrator(t), discoverer: disc}
	form := url.Values{}
	form.Set("source_pod_namespace", "default")
	form.Set("source_pod_name", "vm-a")
	form.Set("dest_node", "cafe\u0301-node")
	form.Set("image", "katamaran:dev")
	req := httptest.NewRequest(http.MethodPost, "/api/migrate", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	app.handleMigrate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when NFD dest==NFC source, got %v: %s", w.Code, w.Body.String())
	}
}

// A terminal result delivered twice for the same migration (replayed
// watch update, recovered worker panic after the terminal switch) must
// record exactly once: counters and history match a single run.
func TestSetMigrationResult_DuplicateDoesNotDoubleCount(t *testing.T) {
	t.Parallel()
	app := &App{}
	app.migrationMutex.Lock()
	app.migrationID = "mig-once"
	app.migrationStart = time.Now()
	app.migrationMutex.Unlock()

	app.setMigrationResult("success", "")
	app.setMigrationResult("success", "")
	app.setMigrationResult("error", "late duplicate")

	app.migrationMutex.Lock()
	if app.migrationsSucceeded != 1 {
		t.Errorf("migrationsSucceeded = %d, want 1", app.migrationsSucceeded)
	}
	if app.migrationsFailed != 0 {
		t.Errorf("migrationsFailed = %d, want 0 (duplicate error must not count)", app.migrationsFailed)
	}
	if app.lastMigrationResult != "success" {
		t.Errorf("lastMigrationResult = %q, want success", app.lastMigrationResult)
	}
	if len(app.migrationHistory) != 1 {
		t.Errorf("history len = %d, want 1", len(app.migrationHistory))
	}
	app.migrationMutex.Unlock()

	// A new migration ID records normally.
	app.migrationMutex.Lock()
	app.migrationID = "mig-twice"
	app.migrationStart = time.Now()
	app.migrationMutex.Unlock()
	app.setMigrationResult("error", "boom")
	app.migrationMutex.Lock()
	if app.migrationsFailed != 1 {
		t.Errorf("migrationsFailed after new migration = %d, want 1", app.migrationsFailed)
	}
	app.migrationMutex.Unlock()
}
