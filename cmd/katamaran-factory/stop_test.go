package main

import (
	"sync"
	"testing"
	"time"
)

// blockingStopper models a wedged handler: GracefulStop never returns
// until released, so only the timeout fallback can unpin shutdown.
type blockingStopper struct {
	release chan struct{}
	mu      sync.Mutex
	stopped bool
}

func (b *blockingStopper) GracefulStop() { <-b.release }

func (b *blockingStopper) Stop() {
	b.mu.Lock()
	b.stopped = true
	b.mu.Unlock()
	defer close(b.release)
}

// TestStopGRPCServerTimesOut pins the shutdown bound: a graceful drain
// that never finishes must be abandoned after the timeout and forced
// with Stop, or one wedged RPC pins factory shutdown (Serve and the
// socket-unlink defer with it) until SIGKILL.
func TestStopGRPCServerTimesOut(t *testing.T) {
	t.Parallel()
	b := &blockingStopper{release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		stopGRPCServer(b, 50*time.Millisecond)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stopGRPCServer did not return after timeout")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.stopped {
		t.Fatal("Stop was not called after graceful-stop timeout")
	}
}

type idleStopper struct{ stopped bool }

func (i *idleStopper) GracefulStop() {}
func (i *idleStopper) Stop()         { i.stopped = true }

func TestStopGRPCServerGraceful(t *testing.T) {
	t.Parallel()
	i := &idleStopper{}
	stopGRPCServer(i, time.Minute)
	if i.stopped {
		t.Fatal("Stop called despite successful graceful stop")
	}
}
