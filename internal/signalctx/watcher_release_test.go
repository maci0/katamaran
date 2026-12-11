package signalctx

import (
	"runtime"
	"testing"
	"time"
)

// TestNotifyStopReleasesWatcher pins the non-signal exit: a caller
// that stops without any signal (normal return) must release the
// watcher goroutine notify spawned, or every Notify call leaks one
// goroutine for the process life.
func TestNotifyStopReleasesWatcher(t *testing.T) {
	before := runtime.NumGoroutine()
	_, stop := notify(func() {})
	stop()
	stop()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			t.Fatalf("watcher goroutine leaked after stop: before=%d now=%d", before, runtime.NumGoroutine())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
