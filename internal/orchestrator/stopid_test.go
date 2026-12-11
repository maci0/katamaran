package orchestrator

import (
	"context"
	"errors"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// Stop deletes the Jobs named after the caller-supplied ID. Production IDs
// are 16 lowercase hex characters (newID); anything else can never have
// been minted by this orchestrator, so Stop must refuse it with
// ErrUnknownID instead of deleting whatever katamaran-source-* Job the
// string happens to name. The controller passes the Migration CR's
// status.migrationID here, which any user who can patch the CR controls.
func TestStopRefusesUnmintedID(t *testing.T) {
	t.Parallel()
	victim := MigrationID("victim-migration")
	cs := fake.NewSimpleClientset(
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: SourceJobName(victim), Namespace: DefaultJobNamespace}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: DestJobName(victim), Namespace: DefaultJobNamespace}},
	)
	n := newFromClient(cs)
	if err := n.Stop(context.Background(), victim); !errors.Is(err, ErrUnknownID) {
		t.Fatalf("Stop(unminted id) = %v, want ErrUnknownID", err)
	}
	jobs, err := cs.BatchV1().Jobs(DefaultJobNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs.Items) != 2 {
		t.Fatalf("Stop deleted %d jobs, want both untouched", 2-len(jobs.Items))
	}
	// Path-shaped garbage must be refused too, not interpolated into a
	// Job name.
	if err := n.Stop(context.Background(), MigrationID("../victim")); !errors.Is(err, ErrUnknownID) {
		t.Fatalf("Stop(path id) = %v, want ErrUnknownID", err)
	}
}
