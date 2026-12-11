// Package signalctx builds the interrupt context the katamaran commands run
// under. The first SIGINT or SIGTERM cancels the context; the second is no
// longer caught, so it terminates the process at the kernel's default
// disposition instead of being swallowed by a handler that keeps running.
package signalctx

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// Notify returns a context cancelled by SIGINT or SIGTERM. The caller defers
// the returned stop, which restores the default signal disposition.
func Notify() (context.Context, context.CancelFunc) {
	return notify(func() {})
}

// notify is Notify with a hook that runs once the signal handler has been
// released, so tests can wait for the release instead of sleeping.
func notify(released func()) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// NotifyContext's stop does not release this goroutine: it blocks on
	// ctx.Done() until a signal fires, so without the second select arm it
	// leaks one goroutine per Notify call for the process life. stopCtx
	// cancels when the caller invokes the returned stop, letting the
	// goroutine exit on whichever path comes first.
	stopCtx, stopWatcher := context.WithCancel(context.Background())
	go func() {
		select {
		case <-ctx.Done():
			stop()
			released()
		case <-stopCtx.Done():
		}
	}()
	return ctx, func() {
		stopWatcher()
		stop()
	}
}
