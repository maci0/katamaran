package orchestrator

import (
	"context"
	"sync"
	"testing"

	"k8s.io/client-go/kubernetes/fake"
)

// TestStartRun_StoppedImmediatelyDoesNotPanic races a Stop against
// startRun's initial PhaseSubmitted/staged sends. The interleaving the
// bare sends allowed: the run is registered, poll starts and is stopped
// (its defer closes run.updates under sendMu), and a sender blocked on
// the full 8-slot buffer — or about to send the next staged update —
// then sends on the closed channel and panics. startRun must route
// through send, which aborts on finished and holds sendMu.RLock.
func TestStartRun_StoppedImmediatelyDoesNotPanic(t *testing.T) {
	t.Parallel()
	for range 100 {
		n := newFromClient(fake.NewSimpleClientset())
		id := MigrationID("1234567890abcdef")
		staged := make([]StatusUpdate, 32)
		for i := range staged {
			staged[i] = StatusUpdate{ID: id, Phase: PhaseTransferring}
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					t.Errorf("startRun panicked concurrently with Stop: %v", rec)
				}
			}()
			n.startRun(id, SourceJobName(id), DestJobName(id), validRequest(), staged, nil)
		}()
		// Stop reads the run under n.mu and cancels it; poll's defer is
		// the closeUpdates that used to race startRun's initial sends.
		_ = n.Stop(context.Background(), id)
		wg.Wait()
	}
}
