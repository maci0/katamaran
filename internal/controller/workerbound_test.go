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

// TestWorkerSaturationCounters pins the observability side of the bound:
// a refused acquire advances the saturation counter and the busy gauge
// tracks live slots, so a full pool is visible in /metrics instead of
// silently delaying Migrations.
func TestWorkerSaturationCounters(t *testing.T) {
	r := NewReconciler(nil, nil, nil, nil)
	busyBefore := mWorkerBusy.Value()
	satBefore := mWorkerSaturatedTotal.Value()
	for i := 0; i < maxConcurrentMigrations; i++ {
		if !r.tryAcquireWorker() {
			t.Fatalf("slot %d refused before pool was full", i)
		}
	}
	if got, want := mWorkerBusy.Value(), busyBefore+int64(maxConcurrentMigrations); got != want {
		t.Fatalf("busy gauge = %d, want %d at full pool", got, want)
	}
	if r.tryAcquireWorker() {
		t.Fatal("pool admitted beyond capacity")
	}
	if got, want := mWorkerSaturatedTotal.Value(), satBefore+1; got != want {
		t.Fatalf("saturation counter = %d, want %d after one refusal", got, want)
	}
	for i := 0; i < maxConcurrentMigrations; i++ {
		r.releaseWorker()
	}
	if got := mWorkerBusy.Value(); got != busyBefore {
		t.Fatalf("busy gauge = %d, want %d after draining the pool", got, busyBefore)
	}
	// Releasing an empty pool must not drive the gauge negative.
	r.releaseWorker()
	if got := mWorkerBusy.Value(); got != busyBefore {
		t.Fatalf("empty release drove busy gauge to %d, want %d", got, busyBefore)
	}
}
