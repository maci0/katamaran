package dashboard

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestAppRequestLogger_UsesAppClock pins the App logger seam: the
// App-scoped requestLogger hardcoded time.Now, so a scripted App.clock
// (which governs every other dashboard stamp) never governed the
// per-request duration, slow-request decision, or metrics bucket.
// Scripted 6s must record exactly 6000ms and trip slow once per replay.
func TestAppRequestLogger_UsesAppClock(t *testing.T) {
	run := func() (msDelta, slowDelta int64) {
		base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
		calls := 0
		app := &App{clock: func() time.Time {
			calls++
			if calls == 1 {
				return base
			}
			return base.Add(6 * time.Second)
		}}
		inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		msLo := dashboardHTTPRequestDurationMSTotal.Value()
		slowLo := dashboardHTTPSlowRequestsTotal.Value()
		rec := httptest.NewRecorder()
		app.requestLogger(inner).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		return dashboardHTTPRequestDurationMSTotal.Value() - msLo,
			dashboardHTTPSlowRequestsTotal.Value() - slowLo
	}
	ms1, slow1 := run()
	ms2, slow2 := run()
	if ms1 != 6000 || ms2 != 6000 {
		t.Fatalf("scripted ms deltas = %d, %d, want 6000, 6000", ms1, ms2)
	}
	if slow1 != 1 || slow2 != 1 {
		t.Fatalf("scripted slow deltas = %d, %d, want 1, 1", slow1, slow2)
	}
}
