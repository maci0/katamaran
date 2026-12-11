package controller

import (
	"context"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clienttesting "k8s.io/client-go/testing"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// TestRecoverStaleTerminalRevalidatedFresh pins the recovery cache
// contract: the per-tick watch-cache List is only a probe. A terminal
// condition seen there must be confirmed under a fresh (quorum) List
// before recovery patches CR status or runs post-success side effects.
// Here the stale list claims the dest Job Completed while the fresh
// list has no dest Job at all, so recovery must not patch Succeeded.
func TestRecoverStaleTerminalRevalidatedFresh(t *testing.T) {
	const id = "id-stale-complete"
	cr := newMigrationCR("m-stale", []string{finalizerName}, false, map[string]any{
		"phase":       "transferring",
		"migrationID": id,
	})
	rec, dyn, kube := newReconcilerWithCR(t, &fakeOrch{}, cr, completedDestJob(id))
	rec.PollInterval = time.Millisecond
	rec.StatusTimeout = 300 * time.Millisecond

	// Every watch-cache probe reports the (stale) Completed dest Job;
	// every fresh read reports nothing.
	var limits []int64
	kube.PrependReactor("list", "jobs", func(action clienttesting.Action) (bool, runtime.Object, error) {
		la, ok := action.(clienttesting.ListActionImpl)
		if !ok {
			return false, nil, nil
		}
		limits = append(limits, la.ListOptions.Limit)
		if la.ListOptions.ResourceVersion == "0" {
			return true, &batchv1.JobList{Items: []batchv1.Job{completedDestJob(id)}}, nil
		}
		return true, &batchv1.JobList{}, nil
	})

	rec.recover(context.Background(), types.NamespacedName{Namespace: "default", Name: "m-stale"}, cr)

	got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m-stale", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
	if phase == string(orchestrator.PhaseSucceeded) {
		t.Fatalf("recovery patched Succeeded from a stale watch-cache terminal condition; fresh list had no dest Job")
	}
	// Both the per-tick probe and the fresh revalidation must be bounded.
	if len(limits) == 0 {
		t.Fatal("no job lists recorded")
	}
	for _, l := range limits {
		if l != recoverPageSize {
			t.Errorf("recover job list Limit = %d, want %d", l, recoverPageSize)
		}
	}
}
