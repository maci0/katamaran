package httpserve

import (
	"context"
	"errors"
	"net/http"
	"strings"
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
	go func() { done <- Serve(ctx, srv, serve, time.Second, func() {}) }()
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
