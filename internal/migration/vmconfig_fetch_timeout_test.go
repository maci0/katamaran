package migration

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// fetchVMConfigFromPodLog must bound its one-shot scan even when the
// caller passes a deadline-less context: a stalled apiserver proxy would
// otherwise hang writeMigrationMeta (RunDestination) until the Job
// deadline. The handler blocks until the request context dies; the fetch
// must return (nil, nil) promptly once the deadline fires. The const is
// asserted against the sibling cmdlineStreamTTL bound, and the behavioral
// return-on-deadline is exercised with a short caller deadline through
// the same WithTimeout wiring.
func TestFetchVMConfigFromPodLogStalledStreamReturnsOnDeadline(t *testing.T) {
	resetPodLogVMConfig(t)
	if vmConfigFetchTimeout != cmdlineStreamTTL {
		t.Fatalf("vmConfigFetchTimeout = %v, want cmdlineStreamTTL %v (sibling bound)", vmConfigFetchTimeout, cmdlineStreamTTL)
	}
	setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		assertPodLogRequest(t, r, "myns", "mypod")
		// Never write a complete line; block until the client gives up.
		<-r.Context().Done()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	vm, agent := fetchVMConfigFromPodLog(ctx, "myns/mypod")
	if vm != nil || agent != nil {
		t.Fatalf("stalled fetch = (%q, %q), want (nil, nil)", vm, agent)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("stalled fetch took %v, want prompt return on deadline", elapsed)
	}
}
