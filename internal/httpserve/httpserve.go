// Package httpserve holds the leaf HTTP helpers shared by the dashboard
// and mgr servers: listen-address validation, graceful shutdown, and
// Prometheus label quoting. It depends on nothing in this module, so
// neither server need import the other (or mgr's controller) for a helper.
package httpserve

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"
)

// ValidListenAddr reports whether addr is host:port with a resolvable port.
func ValidListenAddr(addr string) bool {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return false
	}
	_, err = net.LookupPort("tcp", port)
	return err == nil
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
	v = strings.ToValidUTF8(v, "�")
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + r.Replace(v) + `"`
}
