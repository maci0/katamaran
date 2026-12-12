package migration

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeProc is a stub implementation of the procFS interface used by the
// resolveSandbox tests. PIDsForSandboxes and NetnsHasIP are driven by simple
// per-uuid maps so each test case can declare exactly which sandboxes match.
type fakeProc struct {
	pids     map[string]int // sandbox uuid -> pid (absent = no process found)
	hasIP    map[int]bool   // pid -> whether netns contains the queried IP
	netnsErr map[int]error  // optional per-pid NetnsHasIP error
}

func (f *fakeProc) PIDsForSandboxes(uuids []string) map[string]int {
	out := make(map[string]int, len(uuids))
	for _, uuid := range uuids {
		if pid, ok := f.pids[uuid]; ok {
			out[uuid] = pid
		}
	}
	return out
}

func (f *fakeProc) NetnsHasIP(_ context.Context, pid int, _ string) (bool, error) {
	if f.netnsErr != nil {
		if err, ok := f.netnsErr[pid]; ok {
			return false, err
		}
	}
	return f.hasIP[pid], nil
}

// countingProc wraps fakeProc and records NetnsHasIP calls per PID under a
// mutex, so the concurrent-probe test can prove every sandbox is probed
// exactly once. resolveSandbox fans the probes out to one goroutine per
// sandbox (each writing its own probe slot); the returned match alone
// cannot show a skipped or duplicated probe, so the count is the proof.
type countingProc struct {
	fakeProc

	mu    sync.Mutex
	calls map[int]int
}

func (c *countingProc) NetnsHasIP(ctx context.Context, pid int, ip string) (bool, error) {
	c.mu.Lock()
	if c.calls == nil {
		c.calls = map[int]int{}
	}
	c.calls[pid]++
	c.mu.Unlock()
	return c.fakeProc.NetnsHasIP(ctx, pid, ip)
}

// makeSandboxRoot creates a temp directory with empty subdirectories named
// for each provided sandbox uuid. Returns the temp directory path.
func makeSandboxRoot(t *testing.T, uuids ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, uuid := range uuids {
		if err := os.Mkdir(filepath.Join(root, uuid), 0o755); err != nil {
			t.Fatalf("mkdir sandbox %s: %v", uuid, err)
		}
	}
	return root
}

func TestResolveSandboxByPodIP_SingleMatch(t *testing.T) {
	t.Parallel()

	root := makeSandboxRoot(t, "sb-aaa", "sb-bbb", "sb-ccc")
	fp := &fakeProc{
		pids: map[string]int{
			"sb-aaa": 1001,
			"sb-bbb": 1002,
			"sb-ccc": 1003,
		},
		hasIP: map[int]bool{
			1001: false,
			1002: true, // only this one matches
			1003: false,
		},
	}

	got, err := resolveSandbox(context.Background(), root, fp, "10.0.0.5")
	if err != nil {
		t.Fatalf("resolveSandbox returned error: %v", err)
	}
	if got.Sandbox != "sb-bbb" {
		t.Errorf("Sandbox = %q, want %q", got.Sandbox, "sb-bbb")
	}
	if got.PID != 1002 {
		t.Errorf("PID = %d, want %d", got.PID, 1002)
	}
}

func TestResolveSandboxByPodIP_NoMatch(t *testing.T) {
	t.Parallel()

	root := makeSandboxRoot(t, "sb-x", "sb-y")
	fp := &fakeProc{
		pids:  map[string]int{"sb-x": 11, "sb-y": 22},
		hasIP: map[int]bool{11: false, 22: false},
	}

	_, err := resolveSandbox(context.Background(), root, fp, "10.0.0.42")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "10.0.0.42") {
		t.Errorf("error should mention pod IP; got: %v", err)
	}
}

func TestResolveSandboxByPodIP_AmbiguousMatch(t *testing.T) {
	t.Parallel()

	root := makeSandboxRoot(t, "sb-1", "sb-2", "sb-3")
	fp := &fakeProc{
		pids: map[string]int{
			"sb-1": 100,
			"sb-2": 200,
			"sb-3": 300,
		},
		hasIP: map[int]bool{
			100: true,
			200: true, // ambiguous: two matches
			300: false,
		},
	}

	_, err := resolveSandbox(context.Background(), root, fp, "10.0.0.7")
	if err == nil {
		t.Fatal("expected ambiguous error, got nil")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("error should mention 'ambiguous'; got: %v", err)
	}
}

// TestResolveSandboxByPodIP_ConcurrentProbesEverySandboxOnce pins the
// fork-join in resolveSandbox: NetnsHasIP runs on one goroutine per
// sandbox, each writing its own probe slot. The match result alone
// would also pass if a loop-bound fault probed the first sandbox twice
// and skipped the matching one (or fell back to a serial scan), so this
// counts calls per PID over batch sizes that include 1, an odd count,
// and a count with no PID at all. A planted fault that starts probing
// one sandbox late (skipping probes[0]) fails the count for that PID.
func TestResolveSandboxByPodIP_ConcurrentProbesEverySandboxOnce(t *testing.T) {
	t.Parallel()

	for _, n := range []int{1, 2, 3, 7} {
		t.Run("n="+itoa(n), func(t *testing.T) {
			t.Parallel()
			uuids := make([]string, n)
			pids := make(map[string]int, n)
			hasIP := make(map[int]bool, n)
			pidOf := make(map[int]string, n)
			// The match is the LAST sandbox, the one a truncated fan-out
			// drops first.
			for i := range n {
				uuid := "sb-probe-" + itoa(i)
				uuids[i] = uuid
				pid := 5000 + i
				pids[uuid] = pid
				hasIP[pid] = i == n-1
				pidOf[pid] = uuid
			}
			root := makeSandboxRoot(t, uuids...)
			cp := &countingProc{fakeProc: fakeProc{pids: pids, hasIP: hasIP}}

			got, err := resolveSandbox(context.Background(), root, cp, "10.0.0.9")
			if err != nil {
				t.Fatalf("resolveSandbox n=%d: %v", n, err)
			}
			if want := uuids[n-1]; got.Sandbox != want || got.PID != 5000+n-1 {
				t.Fatalf("resolveSandbox n=%d = %+v, want %s pid %d", n, got, want, 5000+n-1)
			}
			cp.mu.Lock()
			defer cp.mu.Unlock()
			if len(cp.calls) != n {
				t.Fatalf("n=%d: NetnsHasIP called for %d distinct pids %v, want %d", n, len(cp.calls), cp.calls, n)
			}
			for pid, c := range cp.calls {
				if c != 1 {
					t.Fatalf("n=%d: NetnsHasIP(%d) for %s called %d times, want exactly once", n, pid, pidOf[pid], c)
				}
			}
		})
	}

	// A sandbox with no QEMU PID is skipped before the fan-out: it must
	// never be probed, and the remaining probes still run exactly once.
	t.Run("no-pid-sandbox-never-probed", func(t *testing.T) {
		t.Parallel()
		root := makeSandboxRoot(t, "sb-gone", "sb-a", "sb-b")
		cp := &countingProc{fakeProc: fakeProc{
			pids:  map[string]int{"sb-a": 6101, "sb-b": 6102},
			hasIP: map[int]bool{6101: false, 6102: true},
		}}
		got, err := resolveSandbox(context.Background(), root, cp, "10.0.0.9")
		if err != nil {
			t.Fatalf("resolveSandbox: %v", err)
		}
		if got.Sandbox != "sb-b" {
			t.Fatalf("Sandbox = %q, want sb-b", got.Sandbox)
		}
		cp.mu.Lock()
		defer cp.mu.Unlock()
		if cp.calls[6101] != 1 || cp.calls[6102] != 1 || len(cp.calls) != 2 {
			t.Fatalf("calls = %v, want exactly one probe each for 6101 and 6102", cp.calls)
		}
	})
}

func itoa(i int) string {
	// Small local label helper; avoids an import used only for subtest names.
	if i < 10 {
		return string(rune('0' + i))
	}
	return "many"
}

// writeFile is a small helper that writes content to path or fails the test.
func writeFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// setupAPIServer starts an httptest TLS server and wires the package-level
// LookupPodIP injection points to point at it. Returns the server (for caller
// to close) and the cleanup function. The token is fixed to "test-token";
// the handler asserts that the Authorization header carries it.
func setupAPIServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)

	// Encode the test server's CA into a temp dir alongside a fake token
	// and namespace, then point the package-level paths at it.
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	caFile := filepath.Join(dir, "ca.crt")
	nsFile := filepath.Join(dir, "namespace")
	writeFile(t, tokenFile, []byte("test-token"))
	writeFile(t, nsFile, []byte("default"))

	// httptest.NewTLSServer.Certificate() returns the leaf cert; PEM-encode it
	// so the production code path (which expects a CA bundle) can parse it.
	cert := srv.Certificate()
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	writeFile(t, caFile, pemBytes)

	// Sanity: ensure cert parses as expected (catches PEM/DER mistakes early).
	if _, err := x509.ParseCertificate(cert.Raw); err != nil {
		t.Fatalf("parse server cert: %v", err)
	}

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse srv URL: %v", err)
	}

	prevToken, prevCA, prevHost, prevPort := tokenPath, caPath, apiserverHost, apiserverPort
	prevBackoffs := lookupBackoffs
	tokenPath = tokenFile
	caPath = caFile
	apiserverHost = u.Hostname()
	apiserverPort = u.Port()
	lookupBackoffs = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() {
		tokenPath = prevToken
		caPath = prevCA
		apiserverHost = prevHost
		apiserverPort = prevPort
		lookupBackoffs = prevBackoffs
	})

	return srv
}

// TestSharedInClusterClient_TokenRotation pins in-place token rotation.
func TestSharedInClusterClient_TokenRotation(t *testing.T) {
	var got []string
	handler := func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":{"podIP":"10.244.0.1"}}`))
	}
	setupAPIServer(t, handler)
	if _, err := LookupPodIP(context.Background(), "myns", "mypod"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenPath, []byte("rotated-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LookupPodIP(context.Background(), "myns", "mypod"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1] != "Bearer rotated-token" {
		t.Fatalf("tokens=%v want rotated second", got)
	}
}

func TestLookupPodIP_RetryUntilSuccess(t *testing.T) {
	// Not t.Parallel(): this test mutates package-level vars (tokenPath,
	// caPath, apiserverHost, lookupBackoffs) via setupAPIServer, and the
	// other LookupPodIP test does the same. Running them in parallel races.

	var calls atomic.Int32
	handler := func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization header = %q, want %q", got, "Bearer test-token")
		}
		wantPath := "/api/v1/namespaces/myns/pods/mypod"
		if r.URL.Path != wantPath {
			t.Errorf("URL path = %q, want %q", r.URL.Path, wantPath)
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		var payload map[string]any
		if n < 3 {
			payload = map[string]any{"status": map[string]any{"podIP": ""}}
		} else {
			payload = map[string]any{"status": map[string]any{"podIP": "10.244.0.17"}}
		}
		_ = json.NewEncoder(w).Encode(payload)
	}
	setupAPIServer(t, handler)

	ip, err := LookupPodIP(context.Background(), "myns", "mypod")
	if err != nil {
		t.Fatalf("LookupPodIP returned error: %v", err)
	}
	if ip != "10.244.0.17" {
		t.Errorf("ip = %q, want %q", ip, "10.244.0.17")
	}
	if got := calls.Load(); got != 3 {
		t.Errorf("server saw %d requests, want 3", got)
	}
}

func TestLookupPodIP_FailureAfterRetries(t *testing.T) {
	// Not t.Parallel(): see TestLookupPodIP_RetryUntilSuccess.

	var calls atomic.Int32
	handler := func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": map[string]any{"podIP": ""},
		})
	}
	setupAPIServer(t, handler)

	_, err := LookupPodIP(context.Background(), "ns1", "podX")
	if err == nil {
		t.Fatal("expected error after retries, got nil")
	}
	if !strings.Contains(err.Error(), "ns1/podX") {
		t.Errorf("error should mention pod identity; got: %v", err)
	}
	if !strings.Contains(err.Error(), "no IP") {
		t.Errorf("error should mention 'no IP'; got: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Errorf("server saw %d requests, want 3", got)
	}
}

func TestResolveAPIServerHostPort(t *testing.T) {
	tests := []struct {
		name    string
		host    string
		port    string
		want    string
		wantErr string
	}{
		{name: "in-cluster defaults", host: "10.96.0.1", port: "443", want: "443"},
		{name: "non-numeric port is rejected", host: "10.96.0.1", port: "https", wantErr: "not a valid TCP port"},
		{name: "zero port is rejected", host: "10.96.0.1", port: "0", wantErr: "not a valid TCP port"},
		{name: "out-of-range port is rejected", host: "10.96.0.1", port: "99999", wantErr: "not a valid TCP port"},
		{name: "empty port", host: "10.96.0.1", port: "", wantErr: "not set"},
		{name: "empty host", host: "", port: "443", wantErr: "not set"},
		{name: "padded host is rejected", host: " 10.96.0.1 ", port: "443", wantErr: "not a valid host"},
		{name: "host with slash is rejected", host: "10.96.0.1/evil", port: "443", wantErr: "not a valid host"},
		{name: "ipv6 host accepted", host: "::1", port: "443", want: "443"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KUBERNETES_SERVICE_HOST", tt.host)
			t.Setenv("KUBERNETES_SERVICE_PORT", tt.port)
			apiserverHost, apiserverPort = "", ""
			host, port, err := resolveAPIServerHostPort()
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("resolveAPIServerHostPort = %q/%q, want error containing %q", host, port, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %q, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveAPIServerHostPort: %v", err)
			}
			if host != tt.host || port != tt.want {
				t.Fatalf("resolveAPIServerHostPort = %q/%q, want %q/%q", host, port, tt.host, tt.want)
			}
		})
	}
}

// An NFD pod name must address the NFC apiserver object: LookupPodIP
// canonicalizes ns/name before percent-encoding the URL path, so the
// wire bytes match the stored name instead of 404ing.
func TestLookupPodIP_NFDNameCanonicalized(t *testing.T) {
	// Not t.Parallel(): setupAPIServer mutates package-level vars.
	var gotPaths []string
	handler := func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.EscapedPath())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":{"podIP":"10.244.0.9"}}`))
	}
	setupAPIServer(t, handler)
	ip, err := LookupPodIP(context.Background(), "cafe\u0301-ns", "cafe\u0301-pod")
	if err != nil {
		t.Fatalf("LookupPodIP NFD: %v", err)
	}
	if ip != "10.244.0.9" {
		t.Fatalf("ip = %q, want 10.244.0.9", ip)
	}
	want := "/api/v1/namespaces/caf%C3%A9-ns/pods/caf%C3%A9-pod"
	if len(gotPaths) == 0 || gotPaths[0] != want {
		t.Fatalf("request path = %v, want first %q (NFC percent-encoded)", gotPaths, want)
	}
}
