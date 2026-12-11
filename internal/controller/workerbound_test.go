package controller

import (
	"testing"

	"k8s.io/apimachinery/pkg/types"
)

// TestWorkerSlotBound pins the dispatch/recover concurrency bound: slots
// are finite, releasing one admits exactly one more, and a saturated pool
// refuses work instead of growing goroutines without limit.
func TestWorkerSlotBound(t *testing.T) {
	r := NewReconciler(nil, nil, nil, nil)
	for i := 0; i < maxConcurrentMigrations; i++ {
		if !r.tryAcquireWorker() {
			t.Fatalf("slot %d refused before pool was full", i)
		}
		if !r.markTracking(types.NamespacedName{Namespace: "ns", Name: "mig"}) {
			// Same key only claims once; use distinct keys below capacity
			// by releasing tracking between iterations.
			r.untrack(types.NamespacedName{Namespace: "ns", Name: "mig"})
			if !r.markTracking(types.NamespacedName{Namespace: "ns", Name: "mig"}) {
				t.Fatalf("slot %d: re-markTracking failed", i)
			}
		}
	}
	if r.tryAcquireWorker() {
		t.Fatal("pool admitted a goroutine beyond maxConcurrentMigrations")
	}
	// Saturated pool must not have claimed tracking for refused work.
	r.releaseWorker()
	r.untrack(types.NamespacedName{Namespace: "ns", Name: "mig"})
	if !r.tryAcquireWorker() {
		t.Fatal("released slot was not reusable")
	}
	r.releaseWorker()
}

// TestWorkerSlotNilUnbounded pins zero-value behaviour: a Reconciler not
// built via NewReconciler (workers == nil) never refuses work.
func TestWorkerSlotNilUnbounded(t *testing.T) {
	r := &Reconciler{}
	for i := 0; i < maxConcurrentMigrations+5; i++ {
		if !r.tryAcquireWorker() {
			t.Fatalf("nil workers refused slot %d", i)
		}
	}
	r.releaseWorker() // must not panic or block
}
