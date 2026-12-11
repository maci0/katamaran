package controller

import (
	"bytes"
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	clienttesting "k8s.io/client-go/testing"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// replayDispatch runs one scripted dispatch against a scripted clock and
// returns every status patch payload it emitted, in order.
//
// The clock is pinned: every reading returns the same instant, so the
// RAM-coalescing interval never elapses between the scripted refreshes
// and the zero-When terminal stamp falls back to that instant. Running
// the identical script twice must produce byte-identical patch
// sequences; any wall-clock read that escapes the injected clock
// (coalescing, patch stamps) shows up as a diff between the runs.
func replayDispatch(t *testing.T) [][]byte {
	t.Helper()
	const id = "id-replay"
	cr := newMigrationCR("m-replay", []string{finalizerName}, false, nil)
	updates := make(chan orchestrator.StatusUpdate, 16)
	updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseDestStarting, RAMTransferred: 0, RAMTotal: 8000}
	updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseTransferring, RAMTransferred: 1000, RAMTotal: 8000}
	updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseTransferring, RAMTransferred: 2000, RAMTotal: 8000}
	updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseTransferring, RAMTransferred: 3000, RAMTotal: 8000}
	updates <- orchestrator.StatusUpdate{ID: id, Phase: orchestrator.PhaseSucceeded, RAMTransferred: 8000, RAMTotal: 8000, DowntimeMS: 12}
	close(updates)
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{applyID: id, updates: updates}, cr)
	rec.Discoverer = &fakeDiscoverer{podNode: "worker-a", nodeIP: "10.0.0.20"}
	base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	rec.now = func() time.Time { return base }
	rec.dispatch(context.Background(), types.NamespacedName{Namespace: "default", Name: "m-replay"}, cr)

	var patches [][]byte
	for _, a := range dyn.Actions() {
		if a.GetVerb() != "patch" || a.GetSubresource() != "status" {
			continue
		}
		patches = append(patches, bytes.Clone(a.(clienttesting.PatchAction).GetPatch()))
	}
	return patches
}

// TestDispatch_ReplayIsByteIdentical is the determinism gate for the
// controller-side state machine, the counterpart of orchestrator's
// TestNativePoll_ReplayIsByteIdentical: the same scripted update stream
// and scripted clock run twice must emit the same status patch sequence,
// startedAt/completedAt fallbacks included.
func TestDispatch_ReplayIsByteIdentical(t *testing.T) {
	first := replayDispatch(t)
	second := replayDispatch(t)
	if len(first) == 0 {
		t.Fatal("scripted dispatch produced no status patches")
	}
	if len(first) != len(second) {
		t.Fatalf("replay patch count diverged: first %d %q, second %d %q", len(first), first, len(second), second)
	}
	for i := range first {
		if !bytes.Equal(first[i], second[i]) {
			t.Fatalf("patch %d diverged:\n first: %s\nsecond: %s", i, first[i], second[i])
		}
	}
}

// TestDispatch_UsesInjectedClockForStamps pins the seam: with a scripted
// clock, a zero-When terminal update persists completedAt from that
// clock, so two replays write identical CR status.
func TestDispatch_UsesInjectedClockForStamps(t *testing.T) {
	cr := newMigrationCR("m-clock", []string{finalizerName}, false, nil)
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)
	stamp := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	rec.now = func() time.Time { return stamp }
	key := types.NamespacedName{Namespace: "default", Name: "m-clock"}
	if err := rec.patchStatusUpdate(context.Background(), key, orchestrator.StatusUpdate{
		ID: "id-clock", Phase: orchestrator.PhaseSucceeded,
	}, ""); err != nil {
		t.Fatal(err)
	}
	got, err := dyn.Resource(MigrationGVR).Namespace(key.Namespace).Get(context.Background(), key.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	completedAt, _, _ := unstructured.NestedString(got.Object, "status", "completedAt")
	if want := stamp.Format(time.RFC3339); completedAt != want {
		t.Fatalf("completedAt = %q, want scripted clock stamp %q", completedAt, want)
	}
}
