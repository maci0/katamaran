package dashboard

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// A retry whose identity fields arrived NFD (macOS client) after the
// first submission used NFC must replay, not 422 as a different request.
func TestRequestsEqualNFC(t *testing.T) {
	t.Parallel()
	a := orchestrator.Request{
		SourceNode: "caf\u00e9-node", DestNode: "worker-b",
		SourcePod: &orchestrator.PodRef{Namespace: "team-\u00e9", Name: "vm-\u00e9"},
		VMIP:      "10.0.0.5", Image: "katamaran:dev",
	}
	b := a
	b.SourceNode = "cafe\u0301-node"
	b.SourcePod = &orchestrator.PodRef{Namespace: "team-e\u0301", Name: "vm-e\u0301"}
	if !requestsEqual(a, b) {
		t.Fatalf("NFC/NFD twins must compare equal: %+v vs %+v", a, b)
	}
	b.SourceNode = "other-node"
	if requestsEqual(a, b) {
		t.Fatal("different nodes must not compare equal")
	}
}

// The log byte cap must not orphan a combining mark or split a ZWJ
// cluster: the whole straddling cluster is dropped.
func TestAppendLogGraphemeBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		mid  string // cluster straddling maxLogLineSize
		head int    // 'x' count before mid so cap lands mid-cluster
	}{
		{"combining mark", "e\u0301", maxLogLineSize - 1},
		{"ZWJ emoji", "\U0001F468\u200d\U0001F469", maxLogLineSize - 4},
		{"flag", "\U0001F1FA\U0001F1F8", maxLogLineSize - 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app := &App{}
			app.appendLog(strings.Repeat("x", tc.head) + tc.mid + "tail")
			got := app.migrationOutput[0]
			if !utf8.ValidString(got) {
				t.Fatalf("truncated log invalid UTF-8: %q", got)
			}
			if strings.HasSuffix(got[:len(got)-len(" ... [truncated]")], "\u200d") {
				t.Fatalf("truncated log ends in dangling ZWJ: %q", got)
			}
			// No partial cluster: kept text must be x-head only, since
			// mid straddles the cap in every case above.
			want := strings.Repeat("x", tc.head) + " ... [truncated]"
			if got != want {
				t.Fatalf("got %q... want %d x's + marker (len got=%d want=%d)", got[:20], tc.head, len(got), len(want))
			}
		})
	}
}
