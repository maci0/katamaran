package httpserve

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestValidListenAddr(t *testing.T) {
	t.Parallel()
	tests := []struct {
		addr string
		want bool
	}{
		{":8081", true},
		{"0.0.0.0:8081", true},
		{"[::1]:8081", true},
		{"localhost:8081", true},
		{":0", true},
		{":http", true},
		// Padded values validate (callers store the trimmed form, matching
		// the --leader-namespace trim in katamaran-mgr; the predicate
		// itself must not reject what the callers accept) instead of
		// failing startup with a generic invalid-address error that never
		// hints the value was padded.
		{" :8081 ", true},
		{":8081\n", true},
		{"  ", false},
		{" 127.0.0.1:8081 ", true},
		{"localhost", false},
		{":65536", false},
		{"", false},
		// A misspelled IPv4 literal is a usage error, not a DNS name:
		// it must fail validation (exit 2) instead of reaching listen
		// as a runtime lookup failure (exit 1).
		{"256.0.0.1:8081", false},
		{"127.0.0.999:8081", false},
		// Empty/non-numeric labels are not IPv4-shaped: they fall through
		// to hostname validation instead of being rejected as bad IPs.
		// (looksLikeIPv4's empty-label and non-digit branches.)
		{"1..2.3:8081", true},
		{"1.2.3.x:8081", true},
		{"1.2.3:8081", true},
		{"example.com:8081", true},
	}
	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			t.Parallel()
			if got := ValidListenAddr(tt.addr); got != tt.want {
				t.Fatalf("ValidListenAddr(%q) = %v, want %v", tt.addr, got, tt.want)
			}
		})
	}
}

func TestServeListenFailure(t *testing.T) {
	t.Parallel()
	want := errors.New("listen failed")
	if err := Serve(context.Background(), &http.Server{}, func() error { return want }, 0, nil); !errors.Is(err, want) {
		t.Fatalf("error=%v, want %v", err, want)
	}
}

func TestServeDrainsOnCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	serve := func() error {
		close(started)
		<-ctx.Done()
		return http.ErrServerClosed
	}
	srv := &http.Server{}
	done := make(chan error, 1)
	var shutDown atomic.Bool
	go func() {
		done <- Serve(ctx, srv, serve, time.Second, func() { shutDown.Store(true) })
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve=%v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
	// onShutdown is the dashboard's draining-flag flip: if Serve dropped
	// the call, /readyz would keep answering 200 to kubelet during the
	// graceful drain and new traffic would land on a shutting-down pod.
	if !shutDown.Load() {
		t.Fatal("Serve returned after cancel without invoking onShutdown")
	}
}

// TestServeShutdownTimeoutForcesClose pins the force-close branch: a
// handler that ignores graceful shutdown past the timeout must not hang
// Serve forever — srv.Shutdown times out, Serve escalates to srv.Close,
// and the in-flight connection is torn down. Without the Close fallback
// (or if the timeout were ignored) this test times out instead of
// returning the shutdown error, and on a real listener the process
// would never exit on SIGTERM with a stuck request.
func TestServeShutdownTimeoutForcesClose(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release // stuck past the shutdown timeout; released by cleanup
		_, _ = w.Write([]byte("late"))
	})}
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, srv, func() error { return srv.Serve(listener) }, 100*time.Millisecond, nil)
	}()
	respDone := make(chan error, 1)
	go func() {
		// Long client timeout on purpose: the only thing that may end
		// this request promptly is Serve's force-close. A short client
		// timeout would end it anyway and mask a missing Close fallback.
		client := &http.Client{Timeout: 30 * time.Second}
		resp, err := client.Get("http://" + listener.Addr().String() + "/stuck")
		if err == nil {
			resp.Body.Close()
		}
		respDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Serve after shutdown timeout = nil, want the shutdown error (force-close must surface, not swallow)")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after shutdown timeout; force-close fallback missing or timeout ignored")
	}
	// The stuck client connection must have been torn down by Close,
	// promptly — not left hanging until the handler is released at
	// test cleanup or the client times out. (srv.Serve returns on
	// Shutdown even without Close, so Serve's return alone does not
	// prove the escalation happened; the client's fate does. Without
	// Close this select times out and fails.)
	select {
	case err := <-respDone:
		if err == nil {
			t.Fatal("stuck request completed successfully after force-close, want a connection error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stuck client connection not torn down by force-close within 2s of Serve returning")
	}
}

// TestServeJoinsServeErrorAfterShutdown pins the error-join branch: when
// ctx cancellation races a serve failure that is not ErrServerClosed,
// Serve must surface that failure instead of reporting a clean shutdown
// (callers exit 1 on a listen failure; a swallowed serve error would
// exit 0 on a partially-dead listener).
func TestServeJoinsServeErrorAfterShutdown(t *testing.T) {
	t.Parallel()
	want := errors.New("serve blew up")
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	serve := func() error {
		close(started)
		<-ctx.Done()
		return want
	}
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, &http.Server{}, serve, time.Second, nil) }()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, want) {
			t.Fatalf("Serve=%v, want joined serve error %v", err, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}

// TestPlainHeaders pins the header contract deliberately: the mgr debug
// and webhook listeners are the only surfaces PlainHeaders protects, and
// no caller-side test ever asserted the headers were actually emitted —
// deleting Cache-Control (or any line) passed the whole suite. A scrape
// or probe response that becomes cacheable, sniffable, or frameable
// must fail here first.
func TestPlainHeaders(t *testing.T) {
	t.Parallel()
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("probe"))
	})
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	PlainHeaders(next).ServeHTTP(w, req)
	if !called {
		t.Fatal("PlainHeaders did not invoke the next handler")
	}
	if w.Code != http.StatusTeapot {
		t.Fatalf("status=%d, want %d from next handler", w.Code, http.StatusTeapot)
	}
	for header, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Cache-Control":          "no-store",
	} {
		if got := w.Header().Get(header); got != want {
			t.Errorf("%s=%q, want %q", header, got, want)
		}
	}
	// HSTS must stay off plain HTTP (documented on PlainHeaders): a
	// future copy-paste from dashboard securityHeaders would otherwise
	// pin clients to HTTPS this listener does not offer.
	if got := w.Header().Get("Strict-Transport-Security"); got != "" {
		t.Errorf("Strict-Transport-Security=%q, want absent on plain HTTP", got)
	}
}

func TestPromLabelValueEscapesOnlyPrometheusEscapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{`a"b`, `"a\"b"`},
		{`a\b`, `"a\\b"`},
		{"a\nb", `"a\nb"`},
		{"café", `"café"`},
	} {
		if got := PromLabelValue(tc.in); got != tc.want {
			t.Errorf("PromLabelValue(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{"a\x01b", "bad\xff", "tab\t"} {
		got := PromLabelValue(bad)
		if !utf8.ValidString(got) {
			t.Errorf("PromLabelValue(%q) = %q invalid UTF-8", bad, got)
		}
		if strings.Contains(got, `\x`) {
			t.Errorf("PromLabelValue(%q) = %s contains Go-only \\x escape Prometheus rejects", bad, got)
		}
	}
}
