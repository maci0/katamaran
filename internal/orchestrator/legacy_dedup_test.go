package orchestrator

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// A duplicated legacy-mode Apply (no SourcePod, SourceQMP+VMIP instead)
// must join the running migration, not mint a second migration ID and
// create a second set of Jobs against the same live VM. The VM digest
// label is the dedup key; explicit-vs-default QMP socket is one VM.
func TestNative_Apply_LegacyDuplicateJoinsInFlight(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset()
	n := newFromClient(cs)
	ctx := context.Background()
	legacy := func() Request {
		return Request{
			SourceNode: "n1",
			DestNode:   "n2",
			DestIP:     "10.0.0.20",
			Image:      "katamaran:dev",
			SourceQMP:  "/run/vc/vm/custom.sock",
			VMIP:       "10.244.1.5",
		}
	}
	first, err := n.Apply(ctx, legacy())
	if err != nil {
		t.Fatalf("first legacy Apply: %v", err)
	}
	// Retry sends the identical legacy request; same VM.
	retry := legacy()
	second, err := n.Apply(ctx, retry)
	if err != nil {
		t.Fatalf("second legacy Apply: %v", err)
	}
	if second != first {
		t.Fatalf("duplicate legacy Apply id = %q, want join %q", second, first)
	}
	jobs, err := cs.BatchV1().Jobs(DefaultJobNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs.Items) != 2 {
		t.Fatalf("duplicate legacy Apply created %d jobs, want 2", len(jobs.Items))
	}
	for _, j := range jobs.Items {
		if j.Labels[SourceQMPLabel] == "" {
			t.Fatalf("job %s missing %s label", j.Name, SourceQMPLabel)
		}
	}
	// A different VM (different IP) is a genuine new migration.
	other := legacy()
	other.VMIP = "10.244.1.6"
	third, err := n.Apply(ctx, other)
	if err != nil {
		t.Fatalf("different-VM legacy Apply: %v", err)
	}
	if third == first {
		t.Fatal("different VM joined the running migration")
	}
}
