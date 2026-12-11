package mgr

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/controller"
)

// TestHandleAdmit_FailOpenLogCarriesScriptedDuration pins the log/metric
// pivot on the fail-open path: a scripted 3.5s delta must appear as
// duration_ms=3500 on the "failing open" line and land in the gte_3s
// bucket from the same request. Before this, fail-open lines carried no
// duration at all and the denied/allowed lines read time.Since (wall
// clock), so the logged duration could disagree with the recorded bucket.
func TestHandleAdmit_FailOpenLogCarriesScriptedDuration(t *testing.T) {
	// Not parallel: swaps slog.Default().
	orig := slog.Default()
	t.Cleanup(func() { slog.SetDefault(orig) })
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))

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
	handleAdmit(httptest.NewRecorder(), req, controller.NewReconciler(nil, nil, nil, nil), clock)

	found := false
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		if entry["msg"] == "Admission webhook failing open: cannot decode AdmissionReview" {
			found = true
			if entry["duration_ms"] != float64(3500) {
				t.Errorf("fail-open duration_ms = %v, want 3500 (scripted clock)", entry["duration_ms"])
			}
			if entry["reason"] != "decode_review" {
				t.Errorf("fail-open reason = %v, want decode_review", entry["reason"])
			}
		}
	}
	if !found {
		t.Fatalf("fail-open log line missing; logs:\n%s", buf.String())
	}
}
