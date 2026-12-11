package mgr

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/httpserve"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestDebugReadinessDuringShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mux := DebugMux(ctx, false, nil)
	for _, draining := range []bool{false, true} {
		if draining {
			cancel()
		}
		for _, path := range []string{"/healthz", "/readyz"} {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			want := http.StatusOK
			if draining && path == "/readyz" {
				want = http.StatusServiceUnavailable
			}
			if w.Code != want {
				t.Fatalf("%s draining=%v: status=%d, want %d", path, draining, w.Code, want)
			}
		}
	}
}

// TestDebugReadinessFailureCounter pins the metrics side of the
// dependency check: every failed /readyz advances
// katamaran_readiness_failures_total even while its log line stays at
// Debug, and the counter is published by /metrics.
func TestDebugReadinessFailureCounter(t *testing.T) {
	ctx := context.Background()
	down := errors.New("apiserver unreachable")
	mux := DebugMux(ctx, false, func(context.Context) error { return down })
	before := ReadinessFailuresTotal.Value()
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("/readyz status=%d, want 503", w.Code)
		}
	}
	if got, want := ReadinessFailuresTotal.Value(), before+3; got != want {
		t.Fatalf("readiness failure counter = %d, want %d", got, want)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if body := w.Body.String(); !strings.Contains(body, "katamaran_readiness_failures_total") {
		t.Fatalf("/metrics missing readiness counter: %s", body)
	}
}

// TestDebugReadinessChecksDependency pins the split between the two probes:
// /readyz reports 503 while a dependency is down, /healthz keeps returning
// 200 so a dependency outage removes the pod from the webhook Service's
// endpoints without restarting the controller.
func TestDebugReadinessChecksDependency(t *testing.T) {
	ctx := context.Background()
	down := errors.New("apiserver unreachable")
	mux := DebugMux(ctx, false, func(context.Context) error { return down })

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz status=%d, want 503", w.Code)
	}

	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("/healthz status=%d, want 200 during a dependency outage", w.Code)
	}
}

// TestDebugVarsRequiresEnableDebug pins the default: /debug/vars dumps
// runtime memstats with no authentication, so it stays unregistered until
// --enable-debug, matching the dashboard. /metrics keeps serving either way.
func TestDebugVarsRequiresEnableDebug(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, enabled := range []bool{false, true} {
		mux := DebugMux(ctx, enabled, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/debug/vars", nil))
		want := http.StatusNotFound
		if enabled {
			want = http.StatusOK
		}
		if w.Code != want {
			t.Fatalf("enableDebug=%v: /debug/vars status=%d, want %d", enabled, w.Code, want)
		}
		w = httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("enableDebug=%v: /metrics status=%d, want 200", enabled, w.Code)
		}
	}
}

func TestAPIServerReachableDisabledWithoutClient(t *testing.T) {
	t.Parallel()
	if got := APIServerReachable(nil); got != nil {
		t.Fatalf("APIServerReachable(nil) = %v, want nil", got)
	}
}

// TestAPIServerReachableCachesSuccess pins the readinessCacheTTL memo:
// a second check inside the TTL must not pay another apiserver round
// trip, while a failed check is never cached (the outage surfaces on
// the next probe, here by flipping the server down and back up).
func TestAPIServerReachableCachesSuccess(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	up := atomic.Bool{}
	up.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !up.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	kube, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	check := apiServerReachable(kube, func() time.Time { return now })
	if check == nil {
		t.Fatal("APIServerReachable with a client returned nil")
	}
	ctx := context.Background()
	if err := check(ctx); err != nil {
		t.Fatalf("first check: %v", err)
	}
	if err := check(ctx); err != nil {
		t.Fatalf("cached check: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("apiserver hits after two checks within TTL = %d, want 1", got)
	}
	// Failures are never cached: once the TTL lapses the outage must
	// surface, and recovery must be seen on the probe right after.
	up.Store(false)
	now = now.Add(readinessCacheTTL + time.Millisecond)
	if err := check(ctx); err == nil {
		t.Fatal("check after TTL expiry during outage returned nil, want error")
	}
	up.Store(true)
	if err := check(ctx); err != nil {
		t.Fatalf("check after recovery: %v", err)
	}
}

func TestServeHTTPDrainsRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		_, _ = io.WriteString(w, "drained")
	})}
	defer srv.Close()
	done := make(chan error, 1)
	go func() {
		done <- httpserve.Serve(ctx, srv, func() error { return srv.Serve(listener) }, time.Second, func() {})
	}()
	response := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: time.Second * 5}
		resp, err := client.Get("http://" + listener.Addr().String())
		if err == nil {
			defer resp.Body.Close()
			var body []byte
			body, err = io.ReadAll(resp.Body)
			if err == nil && string(body) != "drained" {
				err = errors.New("response was not drained")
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
	select {
	case err := <-done:
		t.Fatalf("server returned before request completed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release <- struct{}{}
	select {
	case err := <-response:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not drain")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
	}
}

func TestServeHTTPListenFailure(t *testing.T) {
	want := errors.New("listen failed")
	if err := httpserve.Serve(context.Background(), &http.Server{}, func() error { return want }, 0, nil); !errors.Is(err, want) {
		t.Fatalf("error=%v, want %v", err, want)
	}
}

func TestWriteProgressMetricsOrder(t *testing.T) {
	t.Parallel()
	snap := map[string]ProgressEntry{
		"mig-b": {Phase: "Transferring", RAMTransferred: 2, RAMTotal: 10, DowntimeMS: 20, AppliedDowntimeMS: 200, RTTMS: 2},
		"mig-c": {Phase: "Succeeded"},
		"mig-a": {Phase: "Failed", RAMTransferred: 1, RAMTotal: 10, DowntimeMS: 10, AppliedDowntimeMS: 100, RTTMS: 1},
	}
	var first, second bytes.Buffer
	WriteProgressMetrics(&first, snap)
	WriteProgressMetrics(&second, snap)
	if first.String() != second.String() {
		t.Fatalf("repeated scrapes of the same snapshot differ:\n%s\n---\n%s", first.String(), second.String())
	}
	want := []string{
		"katamaran_migration_ram_transferred_bytes{migration_id=\"mig-a\"} 1\n",
		"katamaran_migration_ram_transferred_bytes{migration_id=\"mig-b\"} 2\n",
		"katamaran_migration_ram_transferred_bytes{migration_id=\"mig-c\"} 0\n",
		"katamaran_migration_ram_total_bytes{migration_id=\"mig-a\"} 10\n",
		"katamaran_migration_ram_total_bytes{migration_id=\"mig-b\"} 10\n",
		"katamaran_migration_ram_total_bytes{migration_id=\"mig-c\"} 0\n",
		"katamaran_migration_phase{migration_id=\"mig-a\",phase=\"Failed\"} 1\n",
		"katamaran_migration_phase{migration_id=\"mig-b\",phase=\"Transferring\"} 1\n",
		"katamaran_migration_phase{migration_id=\"mig-c\",phase=\"Succeeded\"} 1\n",
		"katamaran_migration_downtime_ms{migration_id=\"mig-a\"} 10\n",
		"katamaran_migration_downtime_ms{migration_id=\"mig-b\"} 20\n",
		"katamaran_migration_downtime_ms{migration_id=\"mig-c\"} 0\n",
		"katamaran_migration_applied_downtime_ms{migration_id=\"mig-a\"} 100\n",
		"katamaran_migration_applied_downtime_ms{migration_id=\"mig-b\"} 200\n",
		"katamaran_migration_applied_downtime_ms{migration_id=\"mig-c\"} 0\n",
		"katamaran_migration_rtt_ms{migration_id=\"mig-a\"} 1\n",
		"katamaran_migration_rtt_ms{migration_id=\"mig-b\"} 2\n",
		"katamaran_migration_rtt_ms{migration_id=\"mig-c\"} 0\n",
	}
	var samples []string
	for line := range strings.SplitSeq(first.String(), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			samples = append(samples, line+"\n")
		}
	}
	if got := strings.Join(samples, ""); got != strings.Join(want, "") {
		t.Fatalf("metric samples differ:\ngot:\n%swant:\n%s", got, strings.Join(want, ""))
	}
}
