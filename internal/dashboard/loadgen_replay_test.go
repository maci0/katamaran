package dashboard

import (
	"testing"
	"time"
)

// TestAddPing_ScriptedClockReplayIdentical pins the loadgen seam: ping
// samples are stamped by App.clock, so a replayed loadgen script emits
// byte-identical PingData.Time values. addPing previously read
// time.Now() directly, escaping the seam every other dashboard stamp
// (history, elapsed) already goes through.
func TestAddPing_ScriptedClockReplayIdentical(t *testing.T) {
	t.Parallel()
	run := func() PingData {
		base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
		app := &App{clock: func() time.Time { return base }}
		app.addPing(1.5, "")
		app.loadgenMutex.Lock()
		defer app.loadgenMutex.Unlock()
		return app.pingLog[len(app.pingLog)-1]
	}
	first, second := run(), run()
	if first != second {
		t.Fatalf("scripted-clock ping diverged across replays: first %+v second %+v", first, second)
	}
	wantTime := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC).Format(time.RFC3339Nano)
	if first.Time != wantTime {
		t.Fatalf("PingData.Time = %q, want scripted clock stamp %q", first.Time, wantTime)
	}
}
