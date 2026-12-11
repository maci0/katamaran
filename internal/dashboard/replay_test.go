package dashboard

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestRequestLogger_ScriptedClockAndIDsReplayIdentical is the dashboard
// determinism gate: the same request stream driven through
// requestLoggerWithClock with a scripted clock produces identical
// response headers across runs. Without the seam, X-Request-Id came from
// crypto/rand and the duration/slow-request decisions from the wall
// clock, so no replay of a handler script could reproduce its own
// output — the exact leak orchestrator's native.ids seam already closed
// for migration IDs.
func TestRequestLogger_ScriptedClockAndIDsReplayIdentical(t *testing.T) {
	t.Parallel()
	run := func() []string {
		n := 0
		ids := func() string {
			n++
			return fmt.Sprintf("%016x", n)
		}
		now := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
		clock := func() time.Time {
			tick := now
			now = now.Add(time.Second)
			return tick
		}
		inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		h := requestLoggerWithClock(inner, clock, ids)
		var got []string
		for range 3 {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
			got = append(got, rec.Header().Get("X-Request-Id"))
		}
		return got
	}
	first, second := run(), run()
	if len(first) != len(second) {
		t.Fatalf("replay diverged in length: %v vs %v", first, second)
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("request %d ID diverged across identical replays: %q vs %q", i, first[i], second[i])
		}
		if first[i] == "" {
			t.Fatalf("request %d produced no X-Request-Id", i)
		}
	}
}

// TestAppNewID_UsesInjectedSource pins the seed seam: handleMigrate (and
// any future dashboard minting) draws from App.ids when wired, so a
// scripted counter makes migration IDs reproducible; unwired Apps fall
// back to generateID's crypto/rand so production entropy is unchanged.
func TestAppNewID_UsesInjectedSource(t *testing.T) {
	t.Parallel()
	n := 0
	app := &App{ids: func() string {
		n++
		return fmt.Sprintf("scripted-%016x", n)
	}}
	if got, want := app.newID(), "scripted-0000000000000001"; got != want {
		t.Fatalf("newID = %q, want scripted %q", got, want)
	}
	if got, want := app.newID(), "scripted-0000000000000002"; got != want {
		t.Fatalf("newID = %q, want scripted %q", got, want)
	}
	// Zero-value App (no wiring) still mints well-formed IDs.
	fallback := (&App{}).newID()
	if len(fallback) != 16 {
		t.Fatalf("fallback ID = %q, want 16-char hex from generateID", fallback)
	}
}

// TestSetMigrationResult_ScriptedClockReplayIdentical pins the clock
// seam: with a scripted App.clock, the history entry stamped at the end
// of a migration (StartedAt/CompletedAt/DurationMS) is byte-identical
// across replays of the same scripted run, instead of depending on how
// much real time the test process spent between the calls.
func TestSetMigrationResult_ScriptedClockReplayIdentical(t *testing.T) {
	t.Parallel()
	run := func() MigrationHistoryEntry {
		base := time.Date(2026, time.September, 18, 3, 4, 5, 0, time.UTC)
		app := &App{migrationStart: base, clock: func() time.Time { return base.Add(1500 * time.Millisecond) }}
		app.setMigrationResult("success", "")
		app.migrationMutex.Lock()
		defer app.migrationMutex.Unlock()
		return app.migrationHistory[len(app.migrationHistory)-1]
	}
	first, second := run(), run()
	if first != second {
		t.Fatalf("scripted-clock history diverged across replays: first %+v second %+v", first, second)
	}
	if first.DurationMS != 1500 {
		t.Fatalf("DurationMS = %d, want scripted 1500", first.DurationMS)
	}
	wantCompleted := time.Date(2026, time.September, 18, 3, 4, 6, 500_000_000, time.UTC).Format(time.RFC3339Nano)
	if first.CompletedAt != wantCompleted {
		t.Fatalf("CompletedAt = %q, want scripted clock stamp %q", first.CompletedAt, wantCompleted)
	}
}
