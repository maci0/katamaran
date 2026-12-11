package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
)

// TestScrapeResultMarker_NoSourcePodLogsDebug pins the silent-loss fix in
// scrapeResultMarker: when no source pod can be resolved within the
// scrape window, the terminal StatusUpdate ships without result/downtime
// stamps, so the failure must be visible at Debug instead of swallowed.
// The context stays live throughout (bounded by the caller's 5s budget),
// so the debug branch fires.
func TestScrapeResultMarker_NoSourcePodLogsDebug(t *testing.T) {
	// Not parallel: replaces the process-global slog default. A parallel
	// sibling would race the swap and could both lose this test's log
	// assertion and read a half-swapped handler in storms of debug logs.
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	n := newFromClient(fake.NewSimpleClientset())
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	res, found := n.scrapeResultMarker(ctx, "katamaran-source-missing", "")
	if found.result || found.downtime {
		t.Fatalf("found = %+v, want both false when no source pod exists", found)
	}
	out := logs.String()
	if !strings.Contains(out, "Final status scrape: no source pod found") ||
		!strings.Contains(out, "katamaran-source-missing") {
		t.Fatalf("expected a debug line naming the source job, got %s", out)
	}
	// The no-pod path must not fabricate stamps: every counter stays
	// zero, or the terminal update would ship bogus downtime/RAM values.
	if res != (scrapeMarkers{}) {
		t.Fatalf("res = %+v, want zero scrapeMarkers when no source pod exists", res)
	}
	// Structured assertions, not substrings: a stray log from another
	// path naming the job, or a JSON-escaping change in the source_job
	// value, must not also satisfy this test.
	var entry map[string]any
	foundLog := false
	for line := range strings.Lines(strings.TrimSpace(logs.String())) {
		var cur map[string]any
		if err := json.Unmarshal([]byte(line), &cur); err != nil {
			t.Fatalf("log line is not JSON: %v (%s)", err, line)
		}
		if cur["msg"] == "Final status scrape: no source pod found" {
			entry = cur
			foundLog = true
		}
	}
	if !foundLog {
		t.Fatalf("expected a debug line naming the source job, got %s", logs.String())
	}
	if entry["level"] != "DEBUG" {
		t.Fatalf("log level = %v, want DEBUG (silent-loss fix)", entry["level"])
	}
	if entry["source_job"] != "katamaran-source-missing" {
		t.Fatalf("source_job = %v, want katamaran-source-missing", entry["source_job"])
	}
	if errStr, _ := entry["error"].(string); errStr == "" {
		t.Fatalf("log entry carries no error cause: %v (full=%s)", entry, logs.String())
	}
}
