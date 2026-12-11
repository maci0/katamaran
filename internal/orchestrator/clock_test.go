package orchestrator

import (
	"context"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// TestInflightForSourcePod_UsesInjectedClock pins the determinism seam:
// the deadline-expiry decision is a pure function of the Job's
// CreationTimestamp, its activeDeadlineSeconds, and the injected clock
// reading. With time.Now() hardwired, the same fixture flips from
// in-flight to expired depending on when the test binary runs, so a
// replayed Apply script cannot reproduce its own guard decision.
func TestInflightForSourcePod_UsesInjectedClock(t *testing.T) {
	t.Parallel()
	req := validRequest()
	created := time.Date(2026, time.September, 18, 1, 0, 0, 0, time.UTC)
	deadline := int64(3600) // one hour
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "migration-job",
			Namespace: DefaultJobNamespace,
			Labels: map[string]string{
				MigrationIDLabel:        "abc123def456",
				SourcePodLabel:          req.SourcePod.Name,
				SourcePodNamespaceLabel: req.SourcePod.Namespace,
			},
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: batchv1.JobSpec{ActiveDeadlineSeconds: &deadline},
	}

	// One minute after creation the Job is live: the guard must join it.
	live := newFromClient(fake.NewSimpleClientset(job))
	live.clock = func() time.Time { return created.Add(time.Minute) }
	id, inflight, err := live.inflightForSourcePod(context.Background(), req)
	if err != nil {
		t.Fatalf("inflightForSourcePod (live): %v", err)
	}
	if !inflight || id != MigrationID("abc123def456") {
		t.Fatalf("live Job: id=%q inflight=%v, want abc123def456/true", id, inflight)
	}

	// Two hours after creation the same Job is past its own deadline:
	// the guard must hand out a fresh migration instead of joining a
	// Job whose pods the kubelet has already killed.
	expired := newFromClient(fake.NewSimpleClientset(job))
	expired.clock = func() time.Time { return created.Add(2 * time.Hour) }
	id, inflight, err = expired.inflightForSourcePod(context.Background(), req)
	if err != nil {
		t.Fatalf("inflightForSourcePod (expired): %v", err)
	}
	if inflight || id != "" {
		t.Fatalf("expired Job: id=%q inflight=%v, want \"\"/false (fresh migration)", id, inflight)
	}
}

// TestSucceededUpdate_UsesInjectedClock pins the stamp seam: the terminal
// update's When (persisted downstream as the CR's completedAt) comes from
// the injected clock, so a replayed poll emits byte-identical updates.
func TestSucceededUpdate_UsesInjectedClock(t *testing.T) {
	t.Parallel()
	n := newFromClient(fake.NewSimpleClientset())
	stamp := time.Date(2026, time.September, 18, 2, 3, 4, 0, time.UTC)
	n.clock = func() time.Time { return stamp }
	run := &nativeRun{resultCaptured: true, resultDowntime: 42}
	u := n.succeededUpdate(context.Background(), MigrationID("abc123def456"), run)
	if !u.When.Equal(stamp) {
		t.Fatalf("When = %v, want scripted clock stamp %v", u.When, stamp)
	}
	if u.DowntimeMS != 42 {
		t.Fatalf("DowntimeMS = %d, want captured 42", u.DowntimeMS)
	}
}
