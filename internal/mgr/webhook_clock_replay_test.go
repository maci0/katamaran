package mgr

import (
	"encoding/json"
	"expvar"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestHandleAdmit_ScriptedClockDurationReplay pins the admission
// duration seam: HandleAdmit read time.Now/time.Since directly, so its
// recorded duration (and bucket) escaped the scripted clock every other
// mgr stamp uses. A scripted 3.5s delta must land byte-identically in
// gte_3s on both replays; wall time would bucket lt_100ms.
func TestHandleAdmit_ScriptedClockDurationReplay(t *testing.T) {
	bucket := func(name string) int64 {
		m := expvar.Get("katamaran_webhook_duration_ms_buckets").(*expvar.Map)
		var v int64
		m.Do(func(kv expvar.KeyValue) {
			if kv.Key == name {
				_ = json.Unmarshal([]byte(kv.Value.String()), &v)
			}
		})
		return v
	}
	run := func() {
		base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
		calls := 0
		clock := func() time.Time {
			calls++
			if calls == 1 {
				return base
			}
			return base.Add(3500 * time.Millisecond)
		}
		req := httptest.NewRequest(http.MethodPost, "/admit", strings.NewReader("this is not json"))
		handleAdmit(httptest.NewRecorder(), req, nil, clock)
	}
	msLo := webhookDurationMSTotal.Value()
	gteLo := bucket("gte_3s")
	run()
	run()
	if got := webhookDurationMSTotal.Value() - msLo; got != 7000 {
		t.Fatalf("scripted duration total delta = %dms, want 7000", got)
	}
	if got := bucket("gte_3s") - gteLo; got != 2 {
		t.Fatalf("gte_3s bucket delta = %d, want 2", got)
	}
	// Nil clock falls back to wall time and still records.
	req := httptest.NewRequest(http.MethodPost, "/admit", strings.NewReader("this is not json"))
	handleAdmit(httptest.NewRecorder(), req, nil, nil)
}
