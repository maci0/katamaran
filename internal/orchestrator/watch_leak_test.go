package orchestrator

import (
	"context"
	"testing"
	"time"
)

// TestNativeRun_DispatchHistoryBounded: a long transfer emits one
// progress update per source marker for hours; history must stay
// capped (keeping the submitted head and the newest tail) instead of
// growing for the life of the run.
func TestNativeRun_DispatchHistoryBounded(t *testing.T) {
	t.Parallel()
	_, cancel := context.WithCancel(context.Background())
	run := &nativeRun{
		updates:  make(chan StatusUpdate, 8),
		cancel:   cancel,
		finished: make(chan struct{}),
	}
	run.ensureDispatcher()
	run.send(StatusUpdate{ID: "hist1", Phase: PhaseSubmitted})
	for i := 0; i < maxRunHistory+100; i++ {
		run.send(StatusUpdate{ID: "hist1", Phase: PhaseTransferring})
	}
	run.send(StatusUpdate{ID: "hist1", Phase: PhaseSucceeded})
	run.closeUpdates()

	deadline := time.Now().Add(5 * time.Second)
	for {
		run.dispatchMu.Lock()
		done := run.dispDone
		n := len(run.history)
		var first, last StatusPhase
		if n > 0 {
			first = run.history[0].Phase
			last = run.history[n-1].Phase
		}
		run.dispatchMu.Unlock()
		if done {
			if n > maxRunHistory {
				t.Fatalf("history len = %d, want <= %d", n, maxRunHistory)
			}
			if first != PhaseSubmitted {
				t.Fatalf("history[0].Phase = %s, want submitted (sequence head kept)", first)
			}
			if last != PhaseSucceeded {
				t.Fatalf("history last = %s, want succeeded (terminal kept)", last)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("dispatcher did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestNativeRun_SubscribeCtxCancelRemovesSub: a Watch caller that
// cancels its context and stops reading must not leave its channel in
// run.subs for the rest of the run.

// TestNativeRun_SubscribeStopReleasedOnDispatchEnd: subscribe's
// context.AfterFunc stop must be retained and released when dispatch
// closes the subscription, not left registered on the caller's ctx
// until that ctx is cancelled. Without the retention the func (and
// the run it closes over) stays in the ctx's after-func list for the
// ctx's whole life even though subs is already gone.
func TestNativeRun_SubscribeStopReleasedOnDispatchEnd(t *testing.T) {
	t.Parallel()
	_, cancel := context.WithCancel(context.Background())
	run := &nativeRun{
		updates:  make(chan StatusUpdate, 8),
		cancel:   cancel,
		finished: make(chan struct{}),
	}
	run.ensureDispatcher()

	ctx, watchCancel := context.WithCancel(context.Background())
	defer watchCancel()
	_ = run.subscribe(ctx)
	run.dispatchMu.Lock()
	stops := len(run.subStops)
	run.dispatchMu.Unlock()
	if stops != 1 {
		t.Fatalf("subStops after subscribe = %d, want 1", stops)
	}
	run.closeUpdates()
	deadline := time.Now().Add(5 * time.Second)
	for {
		run.dispatchMu.Lock()
		stops = len(run.subStops)
		done := run.dispDone
		run.dispatchMu.Unlock()
		if done && stops == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("subStops after dispatch end = %d (dispDone=%v), want 0 stops retained", stops, done)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestNativeRun_SubscribeCtxCancelRemovesSub(t *testing.T) {
	t.Parallel()
	_, cancel := context.WithCancel(context.Background())
	run := &nativeRun{
		updates:  make(chan StatusUpdate, 8),
		cancel:   cancel,
		finished: make(chan struct{}),
	}
	run.ensureDispatcher()
	defer run.closeUpdates()

	ctx, watchCancel := context.WithCancel(context.Background())
	_ = run.subscribe(ctx)
	run.dispatchMu.Lock()
	subs := len(run.subs)
	run.dispatchMu.Unlock()
	if subs != 1 {
		t.Fatalf("subs after subscribe = %d, want 1", subs)
	}
	watchCancel()
	deadline := time.Now().Add(5 * time.Second)
	for {
		run.dispatchMu.Lock()
		subs = len(run.subs)
		run.dispatchMu.Unlock()
		if subs == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("subs after ctx cancel = %d, want 0 (abandoned watcher leaked)", subs)
		}
		time.Sleep(time.Millisecond)
	}
}
