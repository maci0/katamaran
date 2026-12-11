package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// Re-running recovery for a migration whose dest Job already completed
// (controller restart between the terminal status patch and untrack, or
// a second reconcile tick before the patched phase is visible) must not
// double-count the outcome or re-delete the source pod. The status patch
// itself is naturally idempotent (same phase written twice); the counters
// and post-success cleanup are not.
func TestRecoverDestComplete_RerunIsIdempotent(t *testing.T) {
	// Not parallel: asserts deltas on process-global expvar counters.
	cr := newMigrationCR("m-rerun", []string{finalizerName}, false, map[string]any{
		"phase":        "transferring",
		"migrationID":  "id-rerun",
		"sourcePodUID": "uid-rerun",
	})
	_ = unstructured.SetNestedField(cr.Object, "delete", "spec", "sourceCleanup")

	disc := &fakeDiscoverer{}
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr, completedDestJob("id-rerun"))
	rec.Discoverer = disc

	succBefore := mSucceeded.Value()
	resOKBefore := mapValue(mResultsByOutcome, "success")
	key := types.NamespacedName{Namespace: "default", Name: "m-rerun"}

	// Direct recover calls (synchronous, unlike reconcileAll's goroutine).
	// Second run replays the same pre-patch snapshot: a stale list or a
	// restart between patch and untrack hands recover exactly this.
	rec.recover(context.Background(), key, cr)
	rec.recover(context.Background(), key, cr)

	if delta := mSucceeded.Value() - succBefore; delta != 1 {
		t.Fatalf("succeeded delta = %d, want exactly 1 after two recover runs", delta)
	}
	if delta := mapValue(mResultsByOutcome, "success") - resOKBefore; delta != 1 {
		t.Fatalf("results success delta = %d, want exactly 1 after two recover runs", delta)
	}
	if got := disc.deletedPodsSnapshot(); len(got) != 1 {
		t.Fatalf("source pod deletes = %v, want exactly one delete after two recover runs", got)
	}
	got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m-rerun", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
	if phase != string(orchestrator.PhaseSucceeded) {
		t.Fatalf("phase = %q, want succeeded", phase)
	}
}
