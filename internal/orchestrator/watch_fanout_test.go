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
	// startRun calls ensureDispatcher before any send in production;
	// without it dispatch never records history and the old fixed
	// 50ms sleep only ever passed because subscribe() (via Watch)
	// started the dispatcher lazily and then blocked forever waiting
	// for updates already buffered in run.updates... except the
	// buffered sends land before the goroutine starts, so history
	// was empty at subscribe time and the first receive timed out
	// only on loaded hosts. Start it explicitly, as production does.
	run.ensureDispatcher()
	go func() {
		run.send(StatusUpdate{ID: "late1", Phase: PhaseSubmitted})
		run.send(StatusUpdate{ID: "late1", Phase: PhaseSucceeded})
	}()
	// Poll until the dispatcher has recorded both updates instead of
	// sleeping a fixed 50ms: on a loaded CI host the goroutine above may
	// not have run yet, and subscribe() would then replay empty history
	// and block (flake), while on a fast host the sleep is dead time.
	historyLen := func() int {
		run.dispatchMu.Lock()
		defer run.dispatchMu.Unlock()
		return len(run.history)
	}
	deadline := time.Now().Add(5 * time.Second)
	for historyLen() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("dispatcher recorded %d history entries, want 2 (submitted+succeeded)", historyLen())
		}
		time.Sleep(time.Millisecond)
	}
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
	// The terminal must also replay, not just the head: a late watcher
	// that sees only submitted would keep waiting for a phase that
	// already happened (the bug this test exists to pin).
	select {
	case u := <-ch:
		if u.Phase != PhaseSucceeded {
			t.Fatalf("late watcher second = %s, want succeeded", u.Phase)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("late watcher got no terminal update")
	}
}

// TestNativeRun_LateWatcherSeesTerminalPastPreloadBuffer: with more
// updates than the old 16-slot subscriber buffer, a late joiner's
// preload must retain the terminal update instead of silently
// truncating it (closed channel with no terminal phase).
//
// The dispatcher is started explicitly and the test polls recorded
// history until the terminal lands, mirroring
// TestNativeRun_DispatchToLateWatcherAfterTerminal above. Sleeping a
// fixed 50ms instead raced the dispatcher goroutine on loaded hosts
// (subscribe could preload a prefix with no terminal yet) and, because
// run.updates was never closed, drainUpdates burned its full 5s
// deadline on every pass — the suite's slowest orchestrator test for
// no behavioural reason.
func TestNativeRun_LateWatcherSeesTerminalPastPreloadBuffer(t *testing.T) {
	t.Parallel()
	n := newFromClient(fake.NewSimpleClientset())
	_, cancel := context.WithCancel(context.Background())
	run := &nativeRun{
		srcJob:   "s",
		destJob:  "d",
		updates:  make(chan StatusUpdate, maxRunHistory+8),
		cancel:   cancel,
		finished: make(chan struct{}),
	}
	n.mu.Lock()
	n.inflight[MigrationID("late-many")] = run
	n.mu.Unlock()
	run.ensureDispatcher()
	go func() {
		run.send(StatusUpdate{ID: "late-many", Phase: PhaseSubmitted})
		for range 40 {
			run.send(StatusUpdate{ID: "late-many", Phase: PhaseTransferring})
		}
		run.send(StatusUpdate{ID: "late-many", Phase: PhaseSucceeded})
	}()
	historyLen := func() int {
		run.dispatchMu.Lock()
		defer run.dispatchMu.Unlock()
		return len(run.history)
	}
	deadline := time.Now().Add(5 * time.Second)
	for historyLen() < 42 {
		if time.Now().After(deadline) {
			t.Fatalf("dispatcher recorded %d history entries, want 42 (submitted + 40 transferring + succeeded)", historyLen())
		}
		time.Sleep(time.Millisecond)
	}
	ch, err := n.Watch(context.Background(), "late-many")
	if err != nil {
		t.Fatal(err)
	}
	// Read exactly the preloaded history instead of draining until
	// timeout: the run is still live (updates unclosed), so a drain
	// would wait out its deadline. The preload is the behaviour under
	// test; live-delivery is the sibling test's.
	if want := 42; cap(ch) < want {
		t.Fatalf("subscriber buffer cap = %d, want >= %d (preload truncates past it)", cap(ch), want)
	}
	var got []StatusUpdate
	for len(got) < 42 {
		select {
		case u := <-ch:
			got = append(got, u)
		case <-time.After(2 * time.Second):
			t.Fatalf("late watcher got %d preloaded updates, want 42 (all: %+v)", len(got), got)
		}
	}
	if got[0].Phase != PhaseSubmitted {
		t.Fatalf("late watcher first phase = %s, want submitted (all: %+v)", got[0].Phase, got)
	}
	if last := got[len(got)-1]; last.Phase != PhaseSucceeded {
		t.Fatalf("late watcher last = %+v, want terminal succeeded retained (all: %+v)", got, got)
	}
}
