package orchestrator

import (
	"context"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// TestNative_Watch_TwoWatchersBothReceiveTerminal: two concurrent Watch
// callers on the same migration must each observe the terminal update.
// Previously both received the same channel, so updates were split
// between them and whichever lost the terminal value reported
// watch-closed-without-terminal (dashboard/controller treat as failure).
func TestNative_Watch_TwoWatchersBothReceiveTerminal(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("get", "jobs", func(action clienttesting.Action) (bool, runtime.Object, error) {
		ga, ok := action.(clienttesting.GetAction)
		if !ok {
			return false, nil, nil
		}
		name := ga.GetName()
		return true, &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-system"},
			Status: batchv1.JobStatus{
				Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: "True"}},
			},
		}, nil
	})
	n := newFromClient(cs)
	id, err := n.Apply(context.Background(), validRequest())
	if err != nil {
		t.Fatal(err)
	}
	srcJob := "katamaran-source-" + string(id)
	if _, err := cs.CoreV1().Pods(DefaultJobNamespace).Create(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      srcJob + "-pod",
			Namespace: DefaultJobNamespace,
			Labels:    map[string]string{"batch.kubernetes.io/job-name": srcJob},
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	a, err := n.Watch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	b, err := n.Watch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for label, ch := range map[string]<-chan StatusUpdate{"first": a, "second": b} {
		got := drainUpdates(ch, 10*time.Second)
		if len(got) == 0 {
			t.Fatalf("%s watcher got no updates", label)
		}
		if last := got[len(got)-1]; last.Phase != PhaseSucceeded {
			t.Fatalf("%s watcher last phase = %s (all: %+v), want succeeded", label, last.Phase, got)
		}
		if got[0].Phase != PhaseSubmitted {
			t.Fatalf("%s watcher first phase = %s, want submitted (all: %+v)", label, got[0].Phase, got)
		}
	}
}

// TestNativeRun_DispatchToLateWatcherAfterTerminal: a Watch arriving after
// the terminal update but before reaping (still in inflight) must still
// receive the buffered history ending in the terminal phase.
func TestNativeRun_DispatchToLateWatcherAfterTerminal(t *testing.T) {
	t.Parallel()
	n := newFromClient(fake.NewSimpleClientset())
	_, cancel := context.WithCancel(context.Background())
	run := &nativeRun{
		srcJob:   "s",
		destJob:  "d",
		updates:  make(chan StatusUpdate, 8),
		cancel:   cancel,
		finished: make(chan struct{}),
	}
	n.mu.Lock()
	n.inflight[MigrationID("late1")] = run
	n.mu.Unlock()
	go func() {
		run.send(StatusUpdate{ID: "late1", Phase: PhaseSubmitted})
		run.send(StatusUpdate{ID: "late1", Phase: PhaseSucceeded})
	}()
	// Give dispatcher a moment to record history.
	time.Sleep(50 * time.Millisecond)
	ch, err := n.Watch(context.Background(), "late1")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case u := <-ch:
		if u.Phase != PhaseSubmitted {
			t.Fatalf("late watcher first = %s, want submitted", u.Phase)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("late watcher got no history")
	}
}
