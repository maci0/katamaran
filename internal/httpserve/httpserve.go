// Package httpserve holds the leaf HTTP helpers shared by the dashboard
// and mgr servers: listen-address validation, graceful shutdown,
// Prometheus label quoting, and the plain JSON error envelope the
// mgr listeners (debug, webhook) answer with. It depends on nothing in
// this module apart from the logging leaf helpers, so neither server
// need import the other (or mgr's controller) for a helper.
package httpserve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/maci0/katamaran/internal/logging"
)

// ValidListenAddr reports whether addr is host:port with a resolvable port.
// Surrounding whitespace is trimmed first: callers store the trimmed form
// for the listener, so a padded flag value must validate exactly as the
// stored form does instead of failing startup with no hint it was padded.
func ValidListenAddr(addr string) bool {
	addr = strings.TrimSpace(addr)
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return false
	}
	// A dotted-quad spelling that is not a valid IPv4 literal (e.g.
	// 256.0.0.1) must fail as a usage error (exit 2), not fall through
	// to DNS at listen time where it surfaces as a runtime exit 1.
	// Hostnames and valid IP literals (v4 or v6) keep passing.
	if ip := net.ParseIP(host); host != "" && ip == nil && looksLikeIPv4(host) {
		return false
	}
	_, err = net.LookupPort("tcp", port)
	return err == nil
}

// looksLikeIPv4 reports whether host is four dot-separated numeric
// labels: the shape of an IPv4 literal, valid or not.
func looksLikeIPv4(host string) bool {
	parts := strings.Split(host, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

// DefaultShutdownTimeout bounds graceful shutdown when a caller passes
// no explicit timeout.
const DefaultShutdownTimeout = 15 * time.Second

// Serve runs serve until it returns or ctx is cancelled, then runs
// onShutdown (may be nil, e.g. to flip a draining flag) and shuts srv
// down gracefully within timeout (<=0 uses DefaultShutdownTimeout).
func Serve(ctx context.Context, srv *http.Server, serve func() error, timeout time.Duration, onShutdown func()) error {
	if timeout <= 0 {
		timeout = DefaultShutdownTimeout
	}
	done := make(chan error, 1)
	go func() { done <- serve() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	if onShutdown != nil {
		onShutdown()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)
	if err != nil {
		err = errors.Join(err, srv.Close())
	}
	if serveErr := <-done; !errors.Is(serveErr, http.ErrServerClosed) {
		err = errors.Join(err, serveErr)
	}
	return err
}

// PromLabelValue quotes a Prometheus label value using only the escapes
// the text parser accepts (\\, \" and \n). Go %q also emits \xNN for
// control/invalid bytes, which the parser rejects, failing the scrape.
func PromLabelValue(v string) string {
	v = logging.SanitizeUTF8(v)
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + r.Replace(v) + `"`
}

// JSONError writes the shared error envelope {"error": msg} with
// Content-Type application/json and Cache-Control no-store. The mgr
// listeners serve no HTML, so every error they emit uses this shape;
// dashboard keeps its own writeJSON (request-id logging, "allow" field).
func JSONError(w http.ResponseWriter, msg string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// MuxFallback answers requests no registered pattern matched: 405 with
// an Allow header when the path is known under another method, 404
// otherwise, in the JSONError envelope. allowed maps path to Allow value.
func MuxFallback(allowed map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if allow, ok := allowed[r.URL.Path]; ok {
			w.Header().Set("Allow", allow)
			JSONError(w, fmt.Sprintf("Method %s not allowed", r.Method), http.StatusMethodNotAllowed)
			return
		}
		JSONError(w, "Not found", http.StatusNotFound)
	}
}

// PlainHeaders wraps next with the minimal security headers for plain
// HTTP listeners on the pod network that otherwise emit none:
// X-Content-Type-Options nosniff, X-Frame-Options DENY, Cache-Control
// no-store. HSTS is omitted (ignored or wrongly pinned if forwarded);
// dashboard keeps its fuller securityHeaders (CSP etc., HTML surface).
func PlainHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
