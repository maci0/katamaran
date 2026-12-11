package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	fakedyn "k8s.io/client-go/dynamic/fake"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"

	"github.com/maci0/katamaran/internal/orchestrator"
)

func TestSpecToRequest_Minimal(t *testing.T) {
	obj := map[string]any{
		"spec": map[string]any{
			"sourcePod": map[string]any{
				"namespace": "default",
				"name":      "kata-demo",
			},
			"destNode": "worker-b",
			"image":    "localhost/katamaran:dev",
		},
	}
	req, err := specToRequest(obj, "default")
	if err != nil {
		t.Fatalf("specToRequest: %v", err)
	}
	if req.SourcePod == nil || req.SourcePod.Name != "kata-demo" || req.SourcePod.Namespace != "default" {
		t.Errorf("SourcePod = %+v", req.SourcePod)
	}
	if req.DestNode != "worker-b" || req.Image != "localhost/katamaran:dev" {
		t.Errorf("DestNode/Image not set: %+v", req)
	}
	if req.SourceNode != "" || req.DestIP != "" {
		t.Errorf("SourceNode/DestIP must be left empty for the reconciler to fill via Discoverer; got %+v", req)
	}
}

func TestSpecToRequest_AllFields(t *testing.T) {
	obj := map[string]any{
		"spec": map[string]any{
			"sourcePod": map[string]any{
				"namespace": "default",
				"name":      "kata-demo",
			},
			"destPod": map[string]any{
				"namespace": "default",
				"name":      "kata-dest",
			},
			"destNode":        "worker-b",
			"image":           "localhost/katamaran:dev",
			"sharedStorage":   true,
			"replayCmdline":   true,
			"tunnelMode":      "ipip",
			"downtimeMS":      int64(50),
			"autoDowntime":    true,
			"multifdChannels": int64(4),
		},
	}
	req, err := specToRequest(obj, "default")
	if err != nil {
		t.Fatalf("specToRequest: %v", err)
	}
	if !req.SharedStorage || !req.ReplayCmdline || !req.AutoDowntime {
		t.Errorf("bool fields not threaded: %+v", req)
	}
	if req.DowntimeMS != 50 || req.MultifdChannels != 4 || req.TunnelMode != "ipip" {
		t.Errorf("numeric/string fields not threaded: %+v", req)
	}
	if req.DestPod == nil || req.DestPod.Name != "kata-dest" {
		t.Errorf("DestPod not threaded: %+v", req.DestPod)
	}
}

func TestSpecToRequest_MissingRequired(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]any
		want string
	}{
		{
			name: "no sourcePod",
			obj: map[string]any{"spec": map[string]any{
				"destNode": "x", "image": "y",
			}},
			want: "spec.sourcePod",
		},
		{
			name: "no image",
			obj: map[string]any{"spec": map[string]any{
				"sourcePod": map[string]any{"namespace": "default", "name": "p"},
				"destNode":  "x",
			}},
			want: "spec.image is required",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := specToRequest(tc.obj, "default")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

// TestSpecToRequest_PinsPodRefsToCRNamespace locks the cross-namespace
// guard: the controller's ServiceAccount acts on pods cluster-wide, so a
// Migration created in namespace X must not be able to reference (and with
// spec.sourceCleanup, delete) a pod in namespace Y.
func TestSpecToRequest_PinsPodRefsToCRNamespace(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]any
		want string
	}{
		{
			name: "foreign source pod",
			obj: map[string]any{"spec": map[string]any{
				"sourcePod": map[string]any{"namespace": "kube-system", "name": "victim"},
				"destNode":  "x",
				"image":     "y",
			}},
			want: `spec.sourcePod.namespace "kube-system" must match the Migration's own namespace "default"`,
		},
		{
			name: "foreign dest pod",
			obj: map[string]any{"spec": map[string]any{
				"sourcePod": map[string]any{"namespace": "default", "name": "p"},
				"destPod":   map[string]any{"namespace": "kube-system", "name": "victim"},
				"destNode":  "x",
				"image":     "y",
			}},
			want: `spec.destPod.namespace "kube-system" must match the Migration's own namespace "default"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := specToRequest(tc.obj, "default"); err == nil {
				t.Fatal("expected cross-namespace pod reference to be rejected")
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

// The same-namespaced dest pod still has to parse, otherwise the guard above
// could pass by rejecting every destPod.
func TestSpecToRequest_AcceptsSameNamespaceDestPod(t *testing.T) {
	req, err := specToRequest(map[string]any{"spec": map[string]any{
		"sourcePod": map[string]any{"namespace": "default", "name": "p"},
		"destPod":   map[string]any{"namespace": "default", "name": "kata-dest"},
		"destNode":  "x",
		"image":     "y",
	}}, "default")
	if err != nil {
		t.Fatalf("specToRequest: %v", err)
	}
	if req.DestPod == nil || req.DestPod.Name != "kata-dest" || req.DestPod.Namespace != "default" {
		t.Fatalf("DestPod = %+v, want default/kata-dest", req.DestPod)
	}
}

func TestSpecToRequest_OptionalDestNode(t *testing.T) {
	// destNode is now optional: specToRequest should succeed without it.
	obj := map[string]any{
		"spec": map[string]any{
			"sourcePod": map[string]any{"namespace": "default", "name": "p"},
			"image":     "localhost/katamaran:dev",
		},
	}
	req, err := specToRequest(obj, "default")
	if err != nil {
		t.Fatalf("specToRequest: %v", err)
	}
	if req.DestNode != "" {
		t.Fatalf("DestNode = %q, want empty", req.DestNode)
	}
}

func TestSpecToRequest_DestNodeSelector(t *testing.T) {
	obj := map[string]any{
		"spec": map[string]any{
			"sourcePod":        map[string]any{"namespace": "default", "name": "p"},
			"image":            "localhost/katamaran:dev",
			"destNodeSelector": map[string]any{"gpu": "true", "zone": "us-east-1a"},
		},
	}
	req, err := specToRequest(obj, "default")
	if err != nil {
		t.Fatalf("specToRequest: %v", err)
	}
	if len(req.DestNodeSelector) != 2 {
		t.Fatalf("DestNodeSelector = %v, want 2 entries", req.DestNodeSelector)
	}
	if req.DestNodeSelector["gpu"] != "true" {
		t.Fatalf("DestNodeSelector[gpu] = %q, want true", req.DestNodeSelector["gpu"])
	}
}

// Compile-time check: Discoverer is the right shape. Keeps drift between
// the orchestrator package's interface and what Reconciler.dispatch calls
// from showing up at runtime.
var _ orchestrator.Discoverer = (orchestrator.Discoverer)(nil)

// Reconciler-level tests with fake clients.

// fakeOrch is a stub orchestrator.Orchestrator that records calls and
// returns scripted results. Tests only exercise Apply/Watch/Stop here.

type fakeOrchCall struct {
	op string // "Apply" | "Watch" | "Stop"
	id string
}

type fakeOrch struct {
	mu            sync.Mutex
	calls         []fakeOrchCall
	lastReq       orchestrator.Request
	applyID       orchestrator.MigrationID
	applyErr      error
	stopErr       error
	resumeErr     error
	resumeCreated bool
	updates       chan orchestrator.StatusUpdate
}

func (f *fakeOrch) Apply(_ context.Context, req orchestrator.Request) (orchestrator.MigrationID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastReq = req
	f.calls = append(f.calls, fakeOrchCall{op: "Apply", id: string(f.applyID)})
	return f.applyID, f.applyErr
}
func (f *fakeOrch) Watch(_ context.Context, id orchestrator.MigrationID) (<-chan orchestrator.StatusUpdate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeOrchCall{op: "Watch", id: string(id)})
	if f.updates == nil {
		ch := make(chan orchestrator.StatusUpdate)
		close(ch)
		return ch, nil
	}
	return f.updates, nil
}
func (f *fakeOrch) Stop(_ context.Context, id orchestrator.MigrationID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeOrchCall{op: "Stop", id: string(id)})
	return f.stopErr
}
func (f *fakeOrch) Resume(_ context.Context, id orchestrator.MigrationID, req orchestrator.Request) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeOrchCall{op: "Resume", id: string(id)})
	f.lastReq = req
	return f.resumeCreated, f.resumeErr
}
func (f *fakeOrch) callsFor(op string) []fakeOrchCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeOrchCall
	for _, c := range f.calls {
		if c.op == op {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeOrch) lastRequest() orchestrator.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastReq
}

type fakeDiscoverer struct {
	mu            sync.Mutex
	podNode       string
	podUID        string
	nodeIP        string
	podNS         string
	podName       string
	node          string
	podScheduling orchestrator.PodScheduling
	podNodeErr    error
	nodeIPErr     error
	schedErr      error
	deletedPods   []string
	orphanedPods  []string
}

func (f *fakeDiscoverer) ListKataPods(context.Context) ([]orchestrator.PodInfo, error) {
	return nil, nil
}

func (f *fakeDiscoverer) ListKataNodes(context.Context) ([]orchestrator.NodeInfo, error) {
	return nil, nil
}

func (f *fakeDiscoverer) LookupPodNode(_ context.Context, namespace, name string) (string, error) {
	f.podNS = namespace
	f.podName = name
	return f.podNode, f.podNodeErr
}

func (f *fakeDiscoverer) NodeExists(context.Context) (bool, error) {
	return f.nodeIP != "" || f.node != "", f.nodeIPErr
}

func (f *fakeDiscoverer) LookupNodeInternalIP(_ context.Context, name string) (string, error) {
	f.node = name
	return f.nodeIP, f.nodeIPErr
}

func (f *fakeDiscoverer) LookupSourcePod(_ context.Context, namespace, name string) (orchestrator.SourcePodInfo, error) {
	f.podNS = namespace
	f.podName = name
	if f.podNodeErr != nil {
		return orchestrator.SourcePodInfo{}, f.podNodeErr
	}
	if f.schedErr != nil {
		return orchestrator.SourcePodInfo{}, f.schedErr
	}
	return orchestrator.SourcePodInfo{Node: f.podNode, UID: f.podUID, PodScheduling: f.podScheduling}, nil
}

func (f *fakeDiscoverer) DeletePod(_ context.Context, ref orchestrator.PodRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	entry := ref.Namespace + "/" + ref.Name
	if ref.UID != "" {
		entry += "@" + ref.UID
	}
	f.deletedPods = append(f.deletedPods, entry)
	return nil
}

func (f *fakeDiscoverer) OrphanAndDeletePod(_ context.Context, ref orchestrator.PodRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	entry := ref.Namespace + "/" + ref.Name
	if ref.UID != "" {
		entry += "@" + ref.UID
	}
	f.orphanedPods = append(f.orphanedPods, entry)
	return nil
}

// deletedPodsSnapshot returns a locked copy of deletedPods. Recovery runs in
// a goroutine, so test assertions must not read the slice unsynchronized.
func (f *fakeDiscoverer) deletedPodsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deletedPods...)
}

func newMigrationCR(name string, finalizers []string, withDeletion bool, status map[string]any) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": "katamaran.io/v1alpha1",
		"kind":       "Migration",
		"metadata": map[string]any{
			"name":      name,
			"namespace": "default",
		},
		"spec": map[string]any{
			"sourcePod": map[string]any{"namespace": "default", "name": "kata-demo"},
			"destNode":  "worker-b",
			"image":     "localhost/katamaran:dev",
		},
	}
	if status != nil {
		obj["status"] = status
	}
	u := &unstructured.Unstructured{Object: obj}
	if len(finalizers) > 0 {
		u.SetFinalizers(finalizers)
	}
	if withDeletion {
		now := metav1.Now()
		u.SetDeletionTimestamp(&now)
	}
	return u
}

// completedDestJob returns the dest Job for a migration id in the Completed state.
func completedDestJob(id string) batchv1.Job {
	return batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "katamaran-dest-" + id,
			Namespace: orchestrator.DefaultJobNamespace,
			Labels: map[string]string{
				orchestrator.MigrationIDLabel: id,
				"app.kubernetes.io/component": "dest",
			},
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{
				{Type: batchv1.JobComplete, Status: "True"},
			},
		},
	}
}

// terminalJob is a source or dest Job carrying one True terminal condition.
// Recovery reads the condition's Reason and Message into status.error, so
// tests that only set the type would pass even if that detail were dropped.
func terminalJob(id, component string, cond batchv1.JobCondition) batchv1.Job {
	cond.Status = corev1.ConditionTrue
	return batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "katamaran-" + component + "-" + id,
			Namespace: orchestrator.DefaultJobNamespace,
			Labels: map[string]string{
				orchestrator.MigrationIDLabel: id,
				"app.kubernetes.io/component": component,
			},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{cond}},
	}
}

func newReconcilerWithCR(t *testing.T, orch orchestrator.Orchestrator, cr *unstructured.Unstructured, jobs ...batchv1.Job) (*Reconciler, *fakedyn.FakeDynamicClient, *fakekube.Clientset) {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "Migration"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "MigrationList"}, &unstructured.UnstructuredList{})
	dyn := fakedyn.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		MigrationGVR: "MigrationList",
	}, cr)
	kubeObjs := make([]runtime.Object, len(jobs))
	for i := range jobs {
		j := jobs[i]
		kubeObjs[i] = &j
	}
	kube := fakekube.NewSimpleClientset(kubeObjs...)
	rec := NewReconciler(dyn, kube, orch, nil)
	rec.AllowedImage = "localhost/katamaran:dev"
	rec.PollInterval = 10 * time.Millisecond
	rec.StatusTimeout = 1 * time.Second
	return rec, dyn, kube
}

type deadlineDiscoverer struct {
	fakeDiscoverer
	err error
}

func (d *deadlineDiscoverer) LookupSourcePod(ctx context.Context, _, _ string) (orchestrator.SourcePodInfo, error) {
	<-ctx.Done()
	d.err = ctx.Err()
	return orchestrator.SourcePodInfo{}, d.err
}

func TestReconcilerRejectsUntrustedImage(t *testing.T) {
	for _, allowed := range []string{"", "localhost/katamaran:trusted"} {
		for _, recovery := range []bool{false, true} {
			t.Run(fmt.Sprintf("allowed=%s/recovery=%t", allowed, recovery), func(t *testing.T) {
				cr := newMigrationCR("image-policy", []string{finalizerName}, false, map[string]any{
					"phase": "Submitted", "migrationID": "image-policy",
				})
				src := batchv1.Job{ObjectMeta: metav1.ObjectMeta{
					Name: "katamaran-source-image-policy", Namespace: orchestrator.DefaultJobNamespace,
					Labels: map[string]string{orchestrator.MigrationIDLabel: "image-policy", "app.kubernetes.io/component": "source"},
				}}
				orch := &fakeOrch{}
				rec, dyn, _ := newReconcilerWithCR(t, orch, cr, src)
				rec.AllowedImage = allowed
				rec.Discoverer = &fakeDiscoverer{podNode: "worker-a", nodeIP: "10.0.0.20"}
				rec.StatusTimeout = 50 * time.Millisecond
				key := types.NamespacedName{Namespace: cr.GetNamespace(), Name: cr.GetName()}
				if recovery {
					rec.recover(context.Background(), key, cr)
				} else {
					rec.dispatch(context.Background(), key, cr)
				}
				for _, op := range []string{"Apply", "Resume"} {
					if calls := orch.callsFor(op); len(calls) != 0 {
						t.Errorf("untrusted image reached %s: %v", op, calls)
					}
				}
				got, err := dyn.Resource(MigrationGVR).Namespace(key.Namespace).Get(context.Background(), key.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
				detail, _, _ := unstructured.NestedString(got.Object, "status", "error")
				if phase != string(orchestrator.PhaseFailed) || !strings.Contains(detail, "image") {
					t.Fatalf("status = %v, want image policy failure", got.Object["status"])
				}
			})
		}
	}
}

func TestReconcilerImageRevocationPreservesCleanup(t *testing.T) {
	cr := newMigrationCR("revoked-image", []string{finalizerName}, false, map[string]any{
		"phase": "transferring", "migrationID": "revoked-image",
	})
	orch := &fakeOrch{}
	rec, dyn, _ := newReconcilerWithCR(t, orch, cr, completedDestJob("revoked-image"))
	rec.AllowedImage = "localhost/katamaran:replacement"
	key := types.NamespacedName{Namespace: cr.GetNamespace(), Name: cr.GetName()}
	rec.recover(context.Background(), key, cr)
	got, err := dyn.Resource(MigrationGVR).Namespace(key.Namespace).Get(context.Background(), key.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
	if phase != string(orchestrator.PhaseSucceeded) {
		t.Fatalf("phase = %q, want succeeded", phase)
	}
	rec.handleDeletion(context.Background(), key, got)
	if calls := orch.callsFor("Stop"); len(calls) != 1 || calls[0].id != "revoked-image" {
		t.Fatalf("Stop calls = %v, want revoked-image", calls)
	}
	got, err = dyn.Resource(MigrationGVR).Namespace(key.Namespace).Get(context.Background(), key.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if hasFinalizer(got) {
		t.Fatal("image revocation prevented finalizer removal")
	}
}

func TestDispatchDiscoveryStatusTimeout(t *testing.T) {
	cr := newMigrationCR("discovery-timeout", nil, false, nil)
	orch := &fakeOrch{}
	rec, dyn, _ := newReconcilerWithCR(t, orch, cr)
	disc := &deadlineDiscoverer{}
	rec.Discoverer = disc
	rec.StatusTimeout = time.Nanosecond
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	rec.dispatch(ctx, types.NamespacedName{Namespace: "default", Name: cr.GetName()}, cr)

	if ctx.Err() != nil {
		t.Fatal("discovery outlived the migration budget and exhausted the parent deadline")
	}
	if disc.err != context.DeadlineExceeded {
		t.Fatalf("discovery error = %v, want deadline exceeded", disc.err)
	}
	if calls := orch.callsFor("Apply"); len(calls) != 0 {
		t.Fatalf("Apply called after discovery timed out: %v", calls)
	}
	got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(ctx, cr.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
	if phase != string(orchestrator.PhaseFailed) {
		t.Fatalf("phase = %q, want Failed", phase)
	}
}

func TestReconciler_AddsFinalizerOnNewCR(t *testing.T) {
	cr := newMigrationCR("m1", nil, false, nil)
	orch := &fakeOrch{applyID: "id-m1"}
	rec, dyn, _ := newReconcilerWithCR(t, orch, cr)
	if err := rec.reconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got, _ := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m1", metav1.GetOptions{})
	if !hasFinalizer(got) {
		t.Fatalf("finalizer missing: %v", got.GetFinalizers())
	}
	// reconcileAll spawns dispatch on a goroutine. With no Discoverer it
	// exits via patchFailedStatus, which bumps the process-global
	// "error" outcome counter. Wait for that goroutine to finish
	// (untrack runs in its defer) before returning, so its counter bump
	// cannot land inside the next serial test's exact-delta window
	// (TestReconciler_DispatchWatchLostRecordsDurationOnce measured
	// delta=2 with this leak: its own 1 + this goroutine's 1, which the
	// old >= 1 assertion silently masked).
	key := types.NamespacedName{Namespace: "default", Name: "m1"}
	deadline := time.Now().Add(5 * time.Second)
	for rec.isTracked(key) {
		if time.Now().After(deadline) {
			t.Fatal("dispatch goroutine for m1 never finished")
		}
		time.Sleep(time.Millisecond)
	}
}

func mapValue(m *expvar.Map, key string) int64 {
	got := m.Get(key)
	if got == nil {
		return 0
	}
	var v int64
	_ = json.Unmarshal([]byte(got.String()), &v)
	return v
}

// A watch that closes without a terminal phase is still a completed
// (error) migration: its duration must land in the duration buckets exactly
// once, alongside the error outcome patchStatusTerminal counts. Dropping
// the duration skews the histogram toward the migrations that reported
// cleanly, hiding watch-loss latency.
func TestReconciler_DispatchWatchLostRecordsDurationOnce(t *testing.T) {
	// Not parallel (no t.Parallel) and must stay that way: it asserts
	// exact deltas on process-global expvar counters, so no other test
	// may run concurrently. Parallel siblings resume only after serial
	// tests finish, which is what makes delta == 1 sound here; relaxing
	// to >= 1 (the old assertion) let a double-recorded duration or a
	// double-counted error outcome pass silently.
	cr := newMigrationCR("m-watchlost", []string{finalizerName}, false, nil)
	updates := make(chan orchestrator.StatusUpdate, 1)
	updates <- orchestrator.StatusUpdate{ID: "id-watchlost", Phase: orchestrator.PhaseTransferring}
	close(updates)
	orch := &fakeOrch{applyID: "id-watchlost", updates: updates}
	rec, _, _ := newReconcilerWithCR(t, orch, cr)
	rec.Discoverer = &fakeDiscoverer{podNode: "worker-a", nodeIP: "10.0.0.20"}

	bucketTotal := func() int64 {
		var total int64
		mDurationBuckets.Do(func(kv expvar.KeyValue) {
			var v int64
			if json.Unmarshal([]byte(kv.Value.String()), &v) == nil {
				total += v
			}
		})
		return total
	}
	errBefore := mapValue(mResultsByOutcome, "error")
	bucketsBefore := bucketTotal()
	key := types.NamespacedName{Namespace: "default", Name: "m-watchlost"}
	rec.dispatch(context.Background(), key, cr)
	if delta := bucketTotal() - bucketsBefore; delta != 1 {
		t.Fatalf("duration bucket delta = %d, want exactly 1 (watch-lost duration recorded once)", delta)
	}
	if delta := mapValue(mResultsByOutcome, "error") - errBefore; delta != 1 {
		t.Fatalf("error outcome delta = %d, want exactly 1 (watch-lost error counted once via patchStatusTerminal)", delta)
	}
}

func TestReconciler_DispatchCompletionLog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		phase   orchestrator.StatusPhase
		err     error
		message string
		level   string
		wantErr string
	}{
		{name: "success", phase: orchestrator.PhaseSucceeded, level: "INFO"},
		{name: "dependency failure", phase: orchestrator.PhaseFailed, err: errors.New("destination job: BackoffLimitExceeded"), message: "dest job failed", level: "ERROR", wantErr: "destination job: BackoffLimitExceeded"},
		{name: "failure without error", phase: orchestrator.PhaseFailed, message: "dest job disappeared", level: "ERROR"},
		{name: "lost watch", phase: orchestrator.PhaseTransferring, level: "ERROR", wantErr: "watch closed without terminal status (last phase transferring)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := os.CreateTemp(t.TempDir(), "dispatch-log")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = file.Close() })
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(file, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			cr := newMigrationCR("m-log", []string{finalizerName}, false, nil)
			updates := make(chan orchestrator.StatusUpdate, 1)
			updates <- orchestrator.StatusUpdate{ID: "id-log", Phase: tc.phase, Error: tc.err, Message: tc.message}
			close(updates)
			orch := &fakeOrch{applyID: "id-log", updates: updates}
			rec, _, _ := newReconcilerWithCR(t, orch, cr)
			rec.Discoverer = &fakeDiscoverer{podNode: "worker-a", nodeIP: "10.0.0.20"}
			key := types.NamespacedName{Namespace: "default", Name: "m-log"}
			rec.dispatch(context.Background(), key, cr)
			data, err := os.ReadFile(file.Name())
			if err != nil {
				t.Fatal(err)
			}
			var completions []map[string]any
			for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
				var entry map[string]any
				if err := json.Unmarshal(line, &entry); err != nil {
					t.Fatal(err)
				}
				if entry["msg"] == "Migration finished" && entry["migration_id"] == "id-log" {
					completions = append(completions, entry)
				}
			}
			if len(completions) != 1 {
				t.Fatalf("completion count = %d, logs: %s", len(completions), data)
			}
			entry := completions[0]
			if entry["level"] != tc.level || entry["migration"] == nil || entry["final_phase"] != string(tc.phase) {
				t.Errorf("completion context = %v", entry)
			}
			if durationMS, ok := entry["duration_ms"].(float64); !ok || durationMS < 0 {
				t.Errorf("missing duration_ms: %v", entry)
			}
			if _, stale := entry["elapsed"]; stale {
				t.Errorf("stale elapsed field (canonical key is duration_ms): %v", entry)
			}
			if tc.wantErr != "" && entry["error"] != tc.wantErr {
				t.Errorf("error = %v, want %q", entry["error"], tc.wantErr)
			}
			if tc.message != "" && entry["message"] != tc.message {
				t.Errorf("message = %v, want %q", entry["message"], tc.message)
			}
		})
	}
}

func TestReconciler_DispatchResolvesPodRequest(t *testing.T) {
	cr := newMigrationCR("m-resolve", []string{finalizerName}, false, nil)
	updates := make(chan orchestrator.StatusUpdate, 1)
	updates <- orchestrator.StatusUpdate{ID: "id-resolve", Phase: orchestrator.PhaseSucceeded}
	close(updates)
	orch := &fakeOrch{applyID: "id-resolve", updates: updates}
	rec, _, _ := newReconcilerWithCR(t, orch, cr)
	disc := &fakeDiscoverer{podNode: "worker-a", nodeIP: "10.0.0.20"}
	rec.Discoverer = disc

	key := types.NamespacedName{Namespace: "default", Name: "m-resolve"}
	rec.dispatch(context.Background(), key, cr)

	if disc.podNS != "default" || disc.podName != "kata-demo" {
		t.Fatalf("LookupPodNode called with %s/%s, want default/kata-demo", disc.podNS, disc.podName)
	}
	if disc.node != "worker-b" {
		t.Fatalf("LookupNodeInternalIP called with %q, want worker-b", disc.node)
	}
	got := orch.lastRequest()
	if got.SourcePod == nil || got.SourcePod.Namespace != "default" || got.SourcePod.Name != "kata-demo" {
		t.Fatalf("SourcePod = %+v, want default/kata-demo", got.SourcePod)
	}
	if got.SourceNode != "worker-a" {
		t.Fatalf("SourceNode = %q, want worker-a", got.SourceNode)
	}
	if got.DestNode != "worker-b" {
		t.Fatalf("DestNode = %q, want worker-b", got.DestNode)
	}
	if got.DestIP != "10.0.0.20" {
		t.Fatalf("DestIP = %q, want 10.0.0.20", got.DestIP)
	}
}

// TestResolveSourcePodDiscovery_FailuresAndSelectorMerge pins two contracts
// dispatch depends on. First, every resolution failure must return an error
// AND leave a Failed status on the CR naming the failed step. That status is
// what a kubectl describe shows the operator, and without the early return
// dispatch would Apply a half-resolved Request (empty SourceNode/DestIP).
// Second, in auto-select mode the source pod's nodeSelector merges with any
// spec.destNodeSelector, with the CRD-level value winning key conflicts
// (the user's explicit constraint must not be silently overridden by the
// source pod's scheduling).
func TestResolveSourcePodDiscovery_FailuresAndSelectorMerge(t *testing.T) {
	t.Parallel()
	key := types.NamespacedName{Namespace: "default", Name: "m-disc"}
	newReq := func(t *testing.T, cr *unstructured.Unstructured) orchestrator.Request {
		t.Helper()
		req, err := specToRequest(cr.Object, key.Namespace)
		if err != nil {
			t.Fatalf("specToRequest: %v", err)
		}
		return req
	}

	tests := []struct {
		name           string
		mutateCR       func(*unstructured.Unstructured)
		disc           *fakeDiscoverer
		wantErr        string
		wantMsg        string // expected status.message on the patched CR
		verify         func(*testing.T, orchestrator.Request)
		skipStatusWant bool // merge/success cases do not write Failed status
	}{
		{
			name:    "no discoverer configured",
			wantErr: "discoverer unavailable",
			wantMsg: "resolve migration",
		},
		{
			name:    "source pod lookup fails",
			disc:    &fakeDiscoverer{podNodeErr: errors.New("apiserver unreachable")},
			wantErr: "apiserver unreachable",
			wantMsg: "resolve source pod node",
		},
		{
			name:    "source pod has no node yet",
			disc:    &fakeDiscoverer{podNode: ""},
			wantErr: "source pod node is empty",
			wantMsg: "resolve source pod node",
		},
		{
			// The node and the scheduling constraints come from one Pod
			// read, so a failure of that read is reported once. The error
			// still has to reach both the caller and the CR status.
			name: "auto-select source pod read fails",
			disc: &fakeDiscoverer{podNodeErr: errors.New("scheduling lookup boom")},
			mutateCR: func(cr *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(cr.Object, nil, "spec", "destNode")
			},
			wantErr: "scheduling lookup boom",
			wantMsg: "resolve source pod node",
		},
		{
			name: "auto-select merges nodeSelectors CRD-wins",
			disc: &fakeDiscoverer{
				podNode: "worker-a",
				podScheduling: orchestrator.PodScheduling{
					NodeSelector: map[string]string{"katamaran.io/enabled": "true", "zone": "us-east-1a"},
					Tolerations: []corev1.Toleration{{
						Key:      "katamaran",
						Operator: corev1.TolerationOpExists,
					}},
				},
			},
			mutateCR: func(cr *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(cr.Object, nil, "spec", "destNode")
				_ = unstructured.SetNestedMap(cr.Object, map[string]any{"zone": "eu-west-1b", "gpu": "true"}, "spec", "destNodeSelector")
			},
			wantErr:        "",
			skipStatusWant: true,
			verify: func(t *testing.T, req orchestrator.Request) {
				t.Helper()
				// CRD-level values win conflicts; source-pod-only keys are added.
				want := map[string]string{"zone": "eu-west-1b", "gpu": "true", "katamaran.io/enabled": "true"}
				if !maps.Equal(req.DestNodeSelector, want) {
					t.Fatalf("DestNodeSelector = %v, want %v", req.DestNodeSelector, want)
				}
				if len(req.DestTolerations) != 1 || req.DestTolerations[0].Key != "katamaran" {
					t.Fatalf("DestTolerations = %+v, want source toleration copied", req.DestTolerations)
				}
				if req.SourceNode != "worker-a" {
					t.Fatalf("SourceNode = %q, want worker-a", req.SourceNode)
				}
			},
		},
		{
			name:    "dest node IP lookup fails",
			disc:    &fakeDiscoverer{podNode: "worker-a", nodeIPErr: errors.New("node gone")},
			wantErr: "node gone",
			wantMsg: "resolve dest node IP",
		},
		{
			name:    "dest node has no InternalIP",
			disc:    &fakeDiscoverer{podNode: "worker-a", nodeIP: ""},
			wantErr: "destination node InternalIP is empty",
			wantMsg: "resolve dest node IP",
		},
		{
			name:    "same-node migration rejected",
			disc:    &fakeDiscoverer{podNode: "worker-b", nodeIP: "10.0.0.20"},
			wantErr: "already runs on destNode",
			wantMsg: "invalid spec",
		},
		{
			// DestNode typed in NFD is the apiserver NFC node: canonicalized
			// at ingestion (specToRequest does not normalize) and rejected
			// as source node; byte equality alone would miss it.
			name: "NFD destNode same-node rejected",
			disc: &fakeDiscoverer{podNode: "caf\u00e9-node", nodeIP: "10.0.0.20"},
			mutateCR: func(cr *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(cr.Object, "cafe\u0301-node", "spec", "destNode")
			},
			wantErr: "already runs on destNode",
			wantMsg: "invalid spec",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cr := newMigrationCR("m-disc", []string{finalizerName}, false, nil)
			if tt.mutateCR != nil {
				tt.mutateCR(cr)
			}
			rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)
			if tt.disc != nil {
				rec.Discoverer = tt.disc
			}

			req := newReq(t, cr)
			err := rec.resolveSourcePodDiscovery(context.Background(), context.Background(), key, &req)

			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected success, got: %v", err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
				}
			}
			if tt.verify != nil {
				tt.verify(t, req)
			}

			got, gerr := dyn.Resource(MigrationGVR).Namespace(key.Namespace).Get(context.Background(), key.Name, metav1.GetOptions{})
			if gerr != nil {
				t.Fatalf("get CR: %v", gerr)
			}
			phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
			message, _, _ := unstructured.NestedString(got.Object, "status", "message")
			errField, _, _ := unstructured.NestedString(got.Object, "status", "error")
			if tt.skipStatusWant {
				if phase != "" {
					t.Fatalf("status.phase = %q, want untouched on success path", phase)
				}
				return
			}
			if phase != string(orchestrator.PhaseFailed) {
				t.Fatalf("status.phase = %q, want %q (failure must be persisted for the operator)", phase, orchestrator.PhaseFailed)
			}
			if !strings.Contains(message, tt.wantMsg) {
				t.Fatalf("status.message = %q, want containing %q", message, tt.wantMsg)
			}
			if !strings.Contains(errField, tt.wantErr) {
				t.Fatalf("status.error = %q, want containing %q", errField, tt.wantErr)
			}
		})
	}
}

func TestReconciler_DispatchCoalescesProgressUpdates(t *testing.T) {
	cr := newMigrationCR("m-coalesce", []string{finalizerName}, false, nil)
	updates := make(chan orchestrator.StatusUpdate, 16)
	updates <- orchestrator.StatusUpdate{ID: "id-coalesce", Phase: orchestrator.PhaseDestStarting}
	// Rapid-fire transferring updates: only RAM counters differ, exactly the
	// shape tailProgress emits per KATAMARAN_PROGRESS marker during bulk RAM
	// transfer.
	for i := int64(1); i <= 8; i++ {
		updates <- orchestrator.StatusUpdate{ID: "id-coalesce", Phase: orchestrator.PhaseTransferring, RAMTransferred: i * 1000, RAMTotal: 8000}
	}
	updates <- orchestrator.StatusUpdate{ID: "id-coalesce", Phase: orchestrator.PhaseSucceeded, RAMTransferred: 8000, DowntimeMS: 12}
	close(updates)
	orch := &fakeOrch{applyID: "id-coalesce", updates: updates}
	rec, dyn, _ := newReconcilerWithCR(t, orch, cr)
	rec.Discoverer = &fakeDiscoverer{podNode: "worker-a", nodeIP: "10.0.0.20"}

	rec.dispatch(context.Background(), types.NamespacedName{Namespace: "default", Name: "m-coalesce"}, cr)

	var statusPatches int
	var sawSucceededPatch bool
	for _, a := range dyn.Actions() {
		if a.GetVerb() != "patch" || a.GetSubresource() != "status" {
			continue
		}
		statusPatches++
		if bytes.Contains(a.(clienttesting.PatchAction).GetPatch(), []byte(string(orchestrator.PhaseSucceeded))) {
			sawSucceededPatch = true
		}
	}
	// Exactly four patches must land: submitted (pre-watch), dest-starting
	// (first watch update), transferring (phase transition), succeeded
	// (terminal). The seven intermediate RAM-only refreshes are coalesced
	// away instead of each becoming an API write.
	if statusPatches != 4 {
		t.Fatalf("status patch count = %d, want 4 (intermediate RAM-only updates must be coalesced)", statusPatches)
	}
	if !sawSucceededPatch {
		t.Fatal("terminal succeeded update was never patched")
	}

	got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m-coalesce", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get m-coalesce: %v", err)
	}
	phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
	if phase != string(orchestrator.PhaseSucceeded) {
		t.Fatalf("final status.phase = %q, want %q", phase, orchestrator.PhaseSucceeded)
	}
	downtime, _, _ := unstructured.NestedInt64(got.Object, "status", "actualDowntimeMS")
	if downtime != 12 {
		t.Fatalf("final status.actualDowntimeMS = %d, want 12 (terminal facts must survive coalescing)", downtime)
	}
}

func TestStatusPatchBackoffSaturates(t *testing.T) {
	if got := statusPatchBackoff(-1); got != statusPatchBackoffBase {
		t.Fatalf("statusPatchBackoff(-1) = %s, want base %s", got, statusPatchBackoffBase)
	}
	big := statusPatchBackoff(100)
	if big != statusPatchBackoff(20) || big <= 0 {
		t.Fatalf("statusPatchBackoff(100) = %s, want saturated %s (positive, no wrap)", big, statusPatchBackoff(20))
	}
}

func TestReconciler_DispatchRetriesFailedStatusWrites(t *testing.T) {
	savedBackoff := statusPatchBackoff
	statusPatchBackoff = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { statusPatchBackoff = savedBackoff })

	cr := newMigrationCR("m-write-retry", nil, false, nil)
	when := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	updates := make(chan orchestrator.StatusUpdate, 3)
	updates <- orchestrator.StatusUpdate{ID: "id-write", Phase: orchestrator.PhaseTransferring, RAMTransferred: 100, RAMTotal: 800}
	updates <- orchestrator.StatusUpdate{ID: "id-write", Phase: orchestrator.PhaseTransferring, RAMTransferred: 200, RAMTotal: 800}
	updates <- orchestrator.StatusUpdate{ID: "id-write", Phase: orchestrator.PhaseSucceeded, When: when, RAMTransferred: 800, RAMTotal: 800, DowntimeMS: 12}
	close(updates)
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{applyID: "id-write", updates: updates}, cr)
	rec.Discoverer = &fakeDiscoverer{podNode: "worker-a", nodeIP: "10.0.0.20"}
	attempts := map[string]int{}
	var terminalPatches [][]byte
	dyn.PrependReactor("patch", "migrations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" {
			return false, nil, nil
		}
		patch := action.(clienttesting.PatchAction).GetPatch()
		var obj map[string]any
		if err := json.Unmarshal(patch, &obj); err != nil {
			t.Fatal(err)
		}
		phase, _, _ := unstructured.NestedString(obj, "status", "phase")
		attempts[phase]++
		if phase == string(orchestrator.PhaseSucceeded) {
			terminalPatches = append(terminalPatches, bytes.Clone(patch))
		}
		if phase != string(orchestrator.PhaseSubmitted) && attempts[phase] == 1 {
			return true, nil, errors.New("temporary status write failure")
		}
		return false, nil, nil
	})

	rec.dispatch(context.Background(), types.NamespacedName{Namespace: "default", Name: cr.GetName()}, cr)

	for _, phase := range []orchestrator.StatusPhase{orchestrator.PhaseTransferring, orchestrator.PhaseSucceeded} {
		if attempts[string(phase)] != 2 {
			t.Errorf("%s patch attempts = %d, want 2", phase, attempts[string(phase)])
		}
	}
	if len(terminalPatches) != 2 || !bytes.Equal(terminalPatches[0], terminalPatches[1]) {
		t.Fatalf("terminal retries changed the status payload: %q", terminalPatches)
	}
	got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), cr.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
	downtime, _, _ := unstructured.NestedInt64(got.Object, "status", "actualDowntimeMS")
	completedAt, _, _ := unstructured.NestedString(got.Object, "status", "completedAt")
	if phase != string(orchestrator.PhaseSucceeded) || downtime != 12 || completedAt != when.Format(time.RFC3339Nano) {
		t.Fatalf("persisted terminal status = %v", got.Object["status"])
	}
}

func TestShouldPatchStatusUpdate(t *testing.T) {
	t.Parallel()
	now := time.Now()
	recent := now.Add(-time.Second)
	old := now.Add(-2 * progressPatchInterval)
	cases := []struct {
		name        string
		u           orchestrator.StatusUpdate
		lastPatched orchestrator.StatusPhase
		lastPatchAt time.Time
		want        bool
	}{
		{"first ever", orchestrator.StatusUpdate{Phase: orchestrator.PhaseTransferring}, "", time.Time{}, true},
		{"phase transition", orchestrator.StatusUpdate{Phase: orchestrator.PhaseCutover}, orchestrator.PhaseTransferring, recent, true},
		{"terminal", orchestrator.StatusUpdate{Phase: orchestrator.PhaseFailed}, orchestrator.PhaseFailed, recent, true},
		{
			name:        "ram refresh too soon",
			u:           orchestrator.StatusUpdate{Phase: orchestrator.PhaseTransferring, RAMTransferred: 5},
			lastPatched: orchestrator.PhaseTransferring,
			lastPatchAt: recent,
			want:        false,
		},
		{
			name:        "ram refresh after interval",
			u:           orchestrator.StatusUpdate{Phase: orchestrator.PhaseTransferring, RAMTransferred: 5},
			lastPatched: orchestrator.PhaseTransferring,
			lastPatchAt: old,
			want:        true,
		},
		{
			name:        "error bearing",
			u:           orchestrator.StatusUpdate{Phase: orchestrator.PhaseTransferring, Error: errors.New("boom")},
			lastPatched: orchestrator.PhaseTransferring,
			lastPatchAt: recent,
			want:        true,
		},
		{
			name:        "applied downtime fact",
			u:           orchestrator.StatusUpdate{Phase: orchestrator.PhaseTransferring, AppliedDowntimeMS: 30},
			lastPatched: orchestrator.PhaseTransferring,
			lastPatchAt: recent,
			want:        true,
		},
		{
			name:        "measured downtime fact",
			u:           orchestrator.StatusUpdate{Phase: orchestrator.PhaseTransferring, DowntimeMS: 7},
			lastPatched: orchestrator.PhaseTransferring,
			lastPatchAt: recent,
			want:        true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := shouldPatchStatusUpdate(tc.u, now, tc.lastPatched, tc.lastPatchAt)
			if got != tc.want {
				t.Fatalf("shouldPatchStatusUpdate = %v, want %v", got, tc.want)
			}
			// The decision must be a pure function of its inputs: it takes
			// the caller's clock reading instead of reading the wall clock
			// itself, so a scheduler stall between two identical calls in a
			// replayed dispatch cannot flip the coalescing outcome.
			if again := shouldPatchStatusUpdate(tc.u, now, tc.lastPatched, tc.lastPatchAt); again != got {
				t.Fatalf("shouldPatchStatusUpdate not deterministic: first %v, repeat %v", got, again)
			}
		})
	}
}

func TestReconciler_DeletionCallsStopAndRemovesFinalizer(t *testing.T) {
	cr := newMigrationCR("m2", []string{finalizerName}, true, map[string]any{
		"phase":       "transferring",
		"migrationID": "id-m2",
	})
	orch := &fakeOrch{}
	rec, dyn, _ := newReconcilerWithCR(t, orch, cr)
	if err := rec.reconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	stops := orch.callsFor("Stop")
	if len(stops) != 1 || stops[0].id != "id-m2" {
		t.Fatalf("Stop calls = %v, want one with id-m2", stops)
	}
	got, _ := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m2", metav1.GetOptions{})
	if hasFinalizer(got) {
		t.Fatalf("finalizer still present: %v", got.GetFinalizers())
	}
}

func TestReconciler_DeletionRetriesStopBeforeRemovingFinalizer(t *testing.T) {
	cr := newMigrationCR("m-stop-retry", []string{finalizerName, "other/finalizer"}, true, map[string]any{
		"phase":       "transferring",
		"migrationID": "id-stop-retry",
	})
	orch := &fakeOrch{stopErr: errors.New("temporary delete failure")}
	rec, dyn, _ := newReconcilerWithCR(t, orch, cr)
	ctx := context.Background()
	for attempt := 0; attempt < 2; attempt++ {
		if err := rec.reconcileAll(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(ctx, cr.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !hasFinalizer(got) {
			t.Fatal("finalizer removed despite failed Job cleanup")
		}
	}
	orch.mu.Lock()
	orch.stopErr = nil
	orch.mu.Unlock()
	if err := rec.reconcileAll(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(ctx, cr.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if hasFinalizer(got) || len(got.GetFinalizers()) != 1 || got.GetFinalizers()[0] != "other/finalizer" {
		t.Fatalf("finalizers after cleanup: %v", got.GetFinalizers())
	}
	if stops := orch.callsFor("Stop"); len(stops) != 3 {
		t.Fatalf("Stop calls = %v, want three attempts", stops)
	}
}

// blockingApplyOrch blocks inside Apply until its context is cancelled,
// letting tests hold dispatch mid-submission.
type blockingApplyOrch struct {
	started chan struct{}
	done    chan struct{}
}

func (b *blockingApplyOrch) Apply(ctx context.Context, _ orchestrator.Request) (orchestrator.MigrationID, error) {
	close(b.started)
	<-ctx.Done()
	close(b.done)
	return "", ctx.Err()
}

func (b *blockingApplyOrch) Watch(_ context.Context, _ orchestrator.MigrationID) (<-chan orchestrator.StatusUpdate, error) {
	ch := make(chan orchestrator.StatusUpdate)
	close(ch)
	return ch, nil
}

func (b *blockingApplyOrch) Stop(_ context.Context, _ orchestrator.MigrationID) error { return nil }

func (b *blockingApplyOrch) Resume(_ context.Context, _ orchestrator.MigrationID, _ orchestrator.Request) (bool, error) {
	return false, nil
}

func TestReconciler_DeletionCancelsInFlightDispatch(t *testing.T) {
	cr := newMigrationCR("m-delrace", []string{finalizerName}, false, nil)
	orch := &blockingApplyOrch{started: make(chan struct{}), done: make(chan struct{})}
	rec, _, _ := newReconcilerWithCR(t, orch, cr)
	rec.Discoverer = &fakeDiscoverer{podNode: "worker-a", nodeIP: "10.0.0.20"}
	// Long budget: without the early setTrackCancel registration, nothing
	// else can unblock Apply within this window.
	rec.StatusTimeout = 10 * time.Minute

	key := types.NamespacedName{Namespace: "default", Name: "m-delrace"}
	if !rec.markTracking(key) {
		t.Fatal("markTracking: expected first claim")
	}
	dispatchDone := make(chan struct{})
	go func() {
		defer close(dispatchDone)
		rec.dispatch(context.Background(), key, cr)
	}()

	select {
	case <-orch.started:
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch never reached Apply")
	}

	delCR := newMigrationCR("m-delrace", []string{finalizerName}, true, nil)
	rec.handleDeletion(context.Background(), key, delCR)

	select {
	case <-dispatchDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handleDeletion did not cancel in-flight dispatch; deleting a brand-new Migration would still create Jobs afterwards")
	}
}

// TestReconciler_DeletionDefersUntilCancelRegistered pins the closed
// claim/cancel window: a tracking entry whose worker has not yet reached
// setTrackCancel must NOT be finalizer-released by handleDeletion, or the
// unstoppable worker would keep creating Jobs for a CR that is already gone.
// The next deletion pass (after the cancel is registered) completes cleanup.
func TestReconciler_DeletionDefersUntilCancelRegistered(t *testing.T) {
	cr := newMigrationCR("m-deldefer", []string{finalizerName}, false, nil)
	orch := &fakeOrch{}
	rec, dyn, _ := newReconcilerWithCR(t, orch, cr)

	key := types.NamespacedName{Namespace: "default", Name: "m-deldefer"}
	if !rec.markTracking(key) {
		t.Fatal("markTracking: expected first claim")
	}

	// Simulate dispatch between markTracking and setTrackCancel.
	rec.handleDeletion(context.Background(), key, newMigrationCR("m-deldefer", []string{finalizerName}, true, nil))

	if calls := orch.callsFor("Stop"); len(calls) != 0 {
		t.Fatalf("Stop called while worker cancel was unregistered: %v", calls)
	}
	got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m-deldefer", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get CR after deferred deletion: %v", err)
	}
	if !hasFinalizer(got) {
		t.Fatal("finalizer removed before the worker's cancel func was registered; dispatch could create Jobs for a deleted Migration")
	}
	rec.mu.Lock()
	_, stillTracked := rec.tracking[key]
	rec.mu.Unlock()
	if !stillTracked {
		t.Fatal("tracking entry dropped during deferred deletion; worker would run untracked")
	}

	// Now the worker registers its cancel; the next deletion pass must
	// complete cleanup: cancel invoked + finalizer removed + untracked.
	cancelled := make(chan struct{})
	rec.setTrackCancel(key, func() { close(cancelled) })
	rec.handleDeletion(context.Background(), key, newMigrationCR("m-deldefer", []string{finalizerName}, true, nil))

	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("handleDeletion did not invoke the registered cancel func")
	}
	got, err = dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m-deldefer", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get CR after completed deletion: %v", err)
	}
	if hasFinalizer(got) {
		t.Fatalf("finalizer still present after completed deletion: %v", got.GetFinalizers())
	}
	rec.mu.Lock()
	_, tracked := rec.tracking[key]
	rec.mu.Unlock()
	if tracked {
		t.Fatal("tracking entry survived completed deletion")
	}
}

// TestReconciler_DeletionCancelsRecoveryLoop verifies that recover registers
// a cancellable context with its tracking entry, so CR deletion stops the
// recovery loop instead of leaving it polling (and running post-success side
// effects) for up to StatusTimeout after the Migration was deleted.
func TestReconciler_DeletionCancelsRecoveryLoop(t *testing.T) {
	cr := newMigrationCR("m-delrec", []string{finalizerName}, false, map[string]any{
		"phase":       "transferring",
		"migrationID": "id-delrec",
	})
	// Source job alive and never terminal; dest absent: recover loops and
	// retries Resume every tick until cancelled.
	srcJob := batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "katamaran-source-id-delrec",
			Namespace: orchestrator.DefaultJobNamespace,
			Labels: map[string]string{
				orchestrator.MigrationIDLabel: "id-delrec",
				"app.kubernetes.io/component": "source",
			},
		},
	}
	orch := &fakeOrch{}
	rec, _, _ := newReconcilerWithCR(t, orch, cr, srcJob)
	rec.StatusTimeout = 10 * time.Minute

	if err := rec.reconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcileAll: %v", err)
	}

	key := types.NamespacedName{Namespace: "default", Name: "m-delrec"}
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec.mu.Lock()
		tk, ok := rec.tracking[key]
		registered := ok && tk.cancel != nil
		rec.mu.Unlock()
		if registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recover goroutine never registered its tracking cancel func")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The recover loop must have polled at least once, otherwise the deletion
	// below proves nothing about cancelling a running loop.
	resumed := false
	for deadline := time.Now().Add(5 * time.Second); !resumed; {
		if len(orch.callsFor("Resume")) > 0 {
			resumed = true
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recover never called Resume before deletion; the loop cancellation is untested")
		}
		time.Sleep(5 * time.Millisecond)
	}

	rec.handleDeletion(context.Background(), key, newMigrationCR("m-delrec", []string{finalizerName}, true, nil))

	deadline = time.Now().Add(5 * time.Second)
	for {
		rec.mu.Lock()
		_, tracked := rec.tracking[key]
		rec.mu.Unlock()
		if !tracked {
			return // recovery loop observed the cancellation and exited
		}
		if time.Now().After(deadline) {
			t.Fatal("recovery loop kept running after CR deletion")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestReconciler_RecoverFromDestComplete(t *testing.T) {
	cr := newMigrationCR("m3", []string{finalizerName}, false, map[string]any{
		"phase":       "transferring",
		"migrationID": "id-m3",
	})
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr, completedDestJob("id-m3"))
	if err := rec.reconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// Recovery runs in a goroutine; allow it a few ticks to converge.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m3", metav1.GetOptions{})
		if err != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
		if phase == string(orchestrator.PhaseSucceeded) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("recovery never patched succeeded")
}

func TestReconciler_RecoverFromAnyNonTerminalPhase(t *testing.T) {
	cr := newMigrationCR("m-cutover", []string{finalizerName}, false, map[string]any{
		"phase":       "cutover",
		"migrationID": "id-cutover",
	})
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr, completedDestJob("id-cutover"))
	if err := rec.reconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m-cutover", metav1.GetOptions{})
		if err != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
		if phase == string(orchestrator.PhaseSucceeded) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("recovery never patched succeeded from cutover")
}

// TestReconciler_RecoverCallsResumeWhenSourceRunningDestMissing covers
// the mid-flight controller-restart case: source job is running, dest
// job was never created (orchestrator goroutine died with the previous
// mgr leader). Recovery must call Orchestrator.Resume so the dest job
// gets created and the migration completes.
func TestReconciler_RecoverCallsResumeWhenSourceRunningDestMissing(t *testing.T) {
	cr := newMigrationCR("m-resume", []string{finalizerName}, false, map[string]any{
		"phase":       "submitted",
		"migrationID": "id-resume",
	})
	srcJob := batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "katamaran-source-id-resume",
			Namespace: orchestrator.DefaultJobNamespace,
			Labels: map[string]string{
				orchestrator.MigrationIDLabel: "id-resume",
				"app.kubernetes.io/component": "source",
			},
		},
		// No terminal condition: still running.
	}
	orch := &fakeOrch{resumeCreated: true}
	rec, _, _ := newReconcilerWithCR(t, orch, cr, srcJob)
	startResumed := mResumed.Value()
	if err := rec.reconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if calls := orch.callsFor("Resume"); len(calls) > 0 {
			if calls[0].id != "id-resume" {
				t.Fatalf("Resume called with id %q, want id-resume", calls[0].id)
			}
			if got := mResumed.Value() - startResumed; got < 1 {
				t.Fatalf("mResumed delta = %d, want >= 1 (created=true should bump counter)", got)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("recovery never called Resume; calls=%v", orch.calls)
}

func TestReconciler_RecoverFromMissingJobs(t *testing.T) {
	cr := newMigrationCR("m4", []string{finalizerName}, false, map[string]any{
		"phase":       "submitted",
		"migrationID": "id-m4",
	})
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr) // no jobs
	if err := rec.reconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m4", metav1.GetOptions{})
		if err != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
		errMsg, _, _ := unstructured.NestedString(got.Object, "status", "message")
		if phase == string(orchestrator.PhaseFailed) && strings.Contains(errMsg, "disappeared") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("recovery never patched failed/disappeared")
}

// TestReconciler_RecoverFailedJobKeepsConditionDetails pins the operator
// contract: a controller restart must not turn a failed Job into a bare
// "failed" phase. The Job condition's Reason and Message are the only
// record of why the migration died, and recovery copies them into
// status.error the same way the live watch does.
func TestReconciler_RecoverFailedJobKeepsConditionDetails(t *testing.T) {
	const (
		reason  = "DeadlineExceeded"
		message = "pod crashed before opening migration listener"
	)
	cases := []struct {
		name    string
		id      string
		jobs    func(id string) []batchv1.Job
		wantMsg string
	}{
		{
			name: "dest-failed",
			id:   "id-failed-dest",
			jobs: func(id string) []batchv1.Job {
				return []batchv1.Job{terminalJob(id, "dest", batchv1.JobCondition{
					Type: batchv1.JobFailed, Reason: reason, Message: message,
				})}
			},
			wantMsg: "recovered: dest job failed",
		},
		{
			name: "source-failed-before-dest-started",
			id:   "id-failed-source",
			jobs: func(id string) []batchv1.Job {
				return []batchv1.Job{terminalJob(id, "source", batchv1.JobCondition{
					Type: batchv1.JobFailed, Reason: reason, Message: message,
				})}
			},
			wantMsg: "recovered: source job failed before dest started",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cr := newMigrationCR(tc.name, []string{finalizerName}, false, map[string]any{
				"phase":       "transferring",
				"migrationID": tc.id,
			})
			rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr, tc.jobs(tc.id)...)
			rec.PollInterval = time.Millisecond
			rec.recover(context.Background(), types.NamespacedName{Namespace: "default", Name: tc.name}, cr)

			got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), tc.name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
			statusMsg, _, _ := unstructured.NestedString(got.Object, "status", "message")
			detail, _, _ := unstructured.NestedString(got.Object, "status", "error")
			if phase != string(orchestrator.PhaseFailed) {
				t.Fatalf("phase = %q, want failed", phase)
			}
			if statusMsg != tc.wantMsg {
				t.Fatalf("message = %q, want %q", statusMsg, tc.wantMsg)
			}
			for _, want := range []string{"reason=" + reason, "message=" + message} {
				if !strings.Contains(detail, want) {
					t.Fatalf("status.error = %q, want it to contain %q", detail, want)
				}
			}
		})
	}
}

func TestMarkTracking_SingleClaim(t *testing.T) {
	rec := &Reconciler{tracking: map[types.NamespacedName]*track{}}
	key := types.NamespacedName{Namespace: "default", Name: "m"}
	if !rec.markTracking(key) {
		t.Fatal("first markTracking should succeed")
	}
	if rec.markTracking(key) {
		t.Fatal("second markTracking should fail until untrack")
	}
	rec.untrack(key)
	if !rec.markTracking(key) {
		t.Fatal("after untrack, markTracking should succeed again")
	}
}

// TestTickOnce_SurvivesPanicAndListErrors pins tickOnce's recovery
// contract: Run drives tickOnce on a ticker for the life of the leader,
// so a panicking reconcile pass must be absorbed (counted in
// mWorkerPanics) and a List failure must surface as a counted
// mReconcileErrors bump: neither may kill the goroutine, which would
// silently halt all reconciliation while the pod stays "healthy".
func TestTickOnce_SurvivesPanicAndListErrors(t *testing.T) {
	// Not parallel: asserts deltas on process-global expvar counters.
	cr := newMigrationCR("m-tick", nil, false, nil)
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)

	startPanics := mWorkerPanics.Value()
	dyn.PrependReactor("*", "*", func(_ clienttesting.Action) (bool, runtime.Object, error) {
		panic("synthetic reconcile panic")
	})
	rec.tickOnce(context.Background()) // must not panic out of the test
	if delta := mWorkerPanics.Value() - startPanics; delta < 1 {
		t.Fatalf("mWorkerPanics delta = %d, want >= 1 after panicking tick", delta)
	}

	// A prepended non-panicking reaction shadows the panic one.
	startErrors := mReconcileErrors.Value()
	dyn.PrependReactor("*", "*", func(_ clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("synthetic list failure")
	})
	rec.tickOnce(context.Background())
	if delta := mReconcileErrors.Value() - startErrors; delta < 1 {
		t.Fatalf("mReconcileErrors delta = %d, want >= 1 after failed tick", delta)
	}
}

// TestUpdateProgressMetricsAndSnapshot pins the contract behind the
// /metrics and debug exports: entries are keyed by migration ID, empty
// IDs are ignored, phase always tracks the latest update while zero
// numeric fields keep their previous value (high-water semantics), and
// MigrationProgressSnapshot returns a copy that can be mutated without
// corrupting the tracked state.
func TestUpdateProgressMetricsAndSnapshot(t *testing.T) {
	// Not parallel: mutates the process-global migrationProgress map.
	const id = "id-progress-test"
	t.Cleanup(func() { migrationProgress.Delete(id) })

	updateProgressMetrics(orchestrator.StatusUpdate{
		ID:             id,
		Phase:          orchestrator.PhaseTransferring,
		RAMTransferred: 100,
		RAMTotal:       200,
	})
	snap := MigrationProgressSnapshot()
	e, ok := snap[id]
	if !ok {
		t.Fatalf("snapshot missing entry for %q: %v", id, snap)
	}
	if e.Phase != string(orchestrator.PhaseTransferring) || e.RAMTransferred != 100 || e.RAMTotal != 200 {
		t.Fatalf("entry = %+v, want transferring with ram 100/200", e)
	}

	// Zero-valued fields must not clobber the previously recorded numbers;
	// the new downtime must still land.
	updateProgressMetrics(orchestrator.StatusUpdate{
		ID:         id,
		Phase:      orchestrator.PhaseCutover,
		DowntimeMS: 42,
	})
	e = MigrationProgressSnapshot()[id]
	if e.Phase != string(orchestrator.PhaseCutover) {
		t.Fatalf("phase = %q, want %q", e.Phase, orchestrator.PhaseCutover)
	}
	if e.RAMTransferred != 100 || e.RAMTotal != 200 {
		t.Fatalf("zero-valued fields overwrote progress: %+v", e)
	}
	if e.DowntimeMS != 42 {
		t.Fatalf("DowntimeMS = %d, want 42", e.DowntimeMS)
	}

	// A snapshot is a copy: mutating it must not affect tracked state.
	snap = MigrationProgressSnapshot()
	snap[id] = MigrationProgressEntry{Phase: "tampered"}
	if got := MigrationProgressSnapshot()[id].Phase; got == "tampered" {
		t.Fatal("MigrationProgressSnapshot leaked internal state: mutating the snapshot changed tracked state")
	}

	// Empty-ID updates must be dropped, not stored under "".
	updateProgressMetrics(orchestrator.StatusUpdate{Phase: orchestrator.PhaseSucceeded})
	if _, ok := MigrationProgressSnapshot()[""]; ok {
		t.Fatal("empty migration ID was stored in progress map")
	}
}

// TestRecover_DropsProgressEntry pins the lifecycle the dispatch path
// already has: recover publishes the same per-migration gauges, and every
// exit, including the ones that return before the poll loop, must drop the
// entry. The map is process-global, so a controller that restarts often
// would otherwise keep one series per recovered migration forever.
func TestRecover_DropsProgressEntry(t *testing.T) {
	// Not parallel: mutates the process-global migrationProgress map.
	const id = "id-recover-progress"
	t.Cleanup(func() { migrationProgress.Delete(id) })

	updateProgressMetrics(orchestrator.StatusUpdate{
		ID:             id,
		Phase:          orchestrator.PhaseTransferring,
		RAMTransferred: 50,
		RAMTotal:       100,
	})

	cr := newMigrationCR("m-recover-progress", []string{finalizerName}, false, map[string]any{
		"phase":       "transferring",
		"migrationID": id,
	})
	rec, _, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)
	rec.PollInterval = time.Millisecond
	rec.recover(context.Background(), types.NamespacedName{Namespace: "default", Name: "m-recover-progress"}, cr)

	if _, ok := MigrationProgressSnapshot()[id]; ok {
		t.Fatalf("progress entry for %q survived recover", id)
	}
}

// Pinned regression: second-precision RFC3339 stamps made a consumer
// recomputing the interval from startedAt/completedAt land up to a second
// away from the true elapsed time (a 200ms migration straddling a second
// boundary read as 1s). The stamps must carry sub-second precision, matching
// the dashboard history contract.
func TestPatchStatusUpdate_StampsCarrySubSecondPrecision(t *testing.T) {
	t.Parallel()
	cr := newMigrationCR("subsecond", []string{finalizerName}, false, nil)
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)
	key := types.NamespacedName{Namespace: "default", Name: "subsecond"}
	started := time.Date(2026, 3, 29, 0, 0, 0, 900000000, time.UTC)
	completed := started.Add(200 * time.Millisecond)
	if err := rec.patchStatusUpdate(context.Background(), key, orchestrator.StatusUpdate{
		ID: "id-subsecond", Phase: orchestrator.PhaseSubmitted, When: started,
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := rec.patchStatusUpdate(context.Background(), key, orchestrator.StatusUpdate{
		ID: "id-subsecond", Phase: orchestrator.PhaseSucceeded, When: completed,
	}, ""); err != nil {
		t.Fatal(err)
	}
	got, err := dyn.Resource(MigrationGVR).Namespace(key.Namespace).Get(context.Background(), key.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	startedAt, _, _ := unstructured.NestedString(got.Object, "status", "startedAt")
	completedAt, _, _ := unstructured.NestedString(got.Object, "status", "completedAt")
	s, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		t.Fatalf("startedAt %q is not RFC3339Nano: %v", startedAt, err)
	}
	c, err := time.Parse(time.RFC3339Nano, completedAt)
	if err != nil {
		t.Fatalf("completedAt %q is not RFC3339Nano: %v", completedAt, err)
	}
	if got := c.Sub(s).Milliseconds(); got != 200 {
		t.Fatalf("completedAt-startedAt = %dms, want 200ms (second-precision stamps lose the sub-second remainder)", got)
	}
}

func TestPatchStatusUpdate_PreservesEventTime(t *testing.T) {
	for _, tc := range []struct {
		phase orchestrator.StatusPhase
		field string
	}{
		{orchestrator.PhaseSubmitted, "startedAt"},
		{orchestrator.PhaseSucceeded, "completedAt"},
		{orchestrator.PhaseFailed, "completedAt"},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			cr := newMigrationCR("event-time", []string{finalizerName}, false, nil)
			rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)
			when := time.Date(2024, time.February, 29, 23, 59, 59, 0, time.FixedZone("UTC-05", -5*60*60))
			key := types.NamespacedName{Namespace: "default", Name: "event-time"}
			if err := rec.patchStatusUpdate(context.Background(), key, orchestrator.StatusUpdate{
				ID: "id-event-time", Phase: tc.phase, When: when,
			}, ""); err != nil {
				t.Fatal(err)
			}
			got, err := dyn.Resource(MigrationGVR).Namespace(key.Namespace).Get(context.Background(), key.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			stamp, _, _ := unstructured.NestedString(got.Object, "status", tc.field)
			if want := "2024-03-01T04:59:59Z"; stamp != want {
				t.Fatalf("%s = %q, want event time %q", tc.field, stamp, want)
			}
		})
	}
}

func TestPatchStatusUpdate_MissingEventTime(t *testing.T) {
	for _, tc := range []struct {
		phase orchestrator.StatusPhase
		field string
	}{
		{orchestrator.PhaseSubmitted, "startedAt"},
		{orchestrator.PhaseSucceeded, "completedAt"},
		{orchestrator.PhaseFailed, "completedAt"},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			cr := newMigrationCR("event-time", []string{finalizerName}, false, nil)
			rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)
			key := types.NamespacedName{Namespace: "default", Name: "event-time"}
			before := time.Now().UTC().Truncate(time.Second)
			if err := rec.patchStatusUpdate(context.Background(), key, orchestrator.StatusUpdate{
				ID:    "id-event-time",
				Phase: tc.phase,
			}, ""); err != nil {
				t.Fatal(err)
			}
			after := time.Now().UTC()
			got, err := dyn.Resource(MigrationGVR).Namespace(key.Namespace).Get(context.Background(), key.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			stamp, _, _ := unstructured.NestedString(got.Object, "status", tc.field)
			when, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil || when.Before(before) || when.After(after) {
				t.Fatalf("%s = %q, want current time between %v and %v (parse error: %v)", tc.field, stamp, before, after, err)
			}
		})
	}
}

func TestPatchStatusUpdate_PersistsProgressAndClearsStaleFields(t *testing.T) {
	cr := newMigrationCR("m5", []string{finalizerName}, false, map[string]any{
		"phase":   "submitted",
		"message": "old message",
		"error":   "old error",
	})
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)
	err := rec.patchStatusUpdate(context.Background(), types.NamespacedName{Namespace: "default", Name: "m5"}, orchestrator.StatusUpdate{
		ID:             "id-m5",
		Phase:          orchestrator.PhaseTransferring,
		RAMTransferred: 123,
		RAMTotal:       456,
	}, "")
	if err != nil {
		t.Fatalf("patchStatusUpdate: %v", err)
	}
	got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m5", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get m5 after first patch: %v", err)
	}
	if phase, _, _ := unstructured.NestedString(got.Object, "status", "phase"); phase != string(orchestrator.PhaseTransferring) {
		t.Fatalf("phase = %q, want transferring", phase)
	}
	if xfer, _, _ := unstructured.NestedInt64(got.Object, "status", "ramTransferred"); xfer != 123 {
		t.Fatalf("ramTransferred = %d, want 123", xfer)
	}
	if total, _, _ := unstructured.NestedInt64(got.Object, "status", "ramTotal"); total != 456 {
		t.Fatalf("ramTotal = %d, want 456", total)
	}
	if _, found, _ := unstructured.NestedString(got.Object, "status", "message"); found {
		t.Fatalf("stale message was not cleared")
	}
	if _, found, _ := unstructured.NestedString(got.Object, "status", "error"); found {
		t.Fatalf("stale error was not cleared")
	}

	err = rec.patchStatusUpdate(context.Background(), types.NamespacedName{Namespace: "default", Name: "m5"}, orchestrator.StatusUpdate{
		ID:         "id-m5",
		Phase:      orchestrator.PhaseSucceeded,
		DowntimeMS: 17,
	}, "")
	if err != nil {
		t.Fatalf("patchStatusUpdate succeeded: %v", err)
	}
	got, err = dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m5", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get m5 after second patch: %v", err)
	}
	if downtime, _, _ := unstructured.NestedInt64(got.Object, "status", "actualDowntimeMS"); downtime != 17 {
		t.Fatalf("actualDowntimeMS = %d, want 17", downtime)
	}
}

func TestSpecToRequest_AdoptVM(t *testing.T) {
	obj := map[string]any{
		"spec": map[string]any{
			"sourcePod": map[string]any{"namespace": "default", "name": "src"},
			"image":     "test:latest",
			"adoptVM":   true,
		},
	}
	req, err := specToRequest(obj, "default")
	if err != nil {
		t.Fatal(err)
	}
	if !req.AdoptVM {
		t.Fatal("expected AdoptVM=true")
	}
}

func TestSpecToRequest_AdoptVM_DefaultFalse(t *testing.T) {
	obj := map[string]any{
		"spec": map[string]any{
			"sourcePod": map[string]any{"namespace": "default", "name": "src"},
			"image":     "test:latest",
		},
	}
	req, err := specToRequest(obj, "default")
	if err != nil {
		t.Fatal(err)
	}
	if req.AdoptVM {
		t.Fatal("expected AdoptVM=false by default")
	}
}

// adoptCR builds a Migration CR with adoptVM and the given sourceCleanup,
// auto-scheduled (no destNode) so dispatch skips the slow adoption-pod
// path while still exercising the source-controller pending mark.
func adoptCR(name, sourceCleanup string) *unstructured.Unstructured {
	spec := map[string]any{
		"sourcePod": map[string]any{"namespace": "default", "name": "kata-demo"},
		"image":     "localhost/katamaran:dev",
		"adoptVM":   true,
	}
	if sourceCleanup != "" {
		spec["sourceCleanup"] = sourceCleanup
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "katamaran.io/v1alpha1",
		"kind":       "Migration",
		"metadata":   map[string]any{"name": name, "namespace": "default"},
		"spec":       spec,
	}}
	u.SetFinalizers([]string{finalizerName})
	return u
}

// sourcePodOwnedBy returns the source pod carrying a controller
// ownerReference of the given kind/uid, as the webhook keys off.
func sourcePodOwnedBy(kind string, uid types.UID) *corev1.Pod {
	ctrl := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "kata-demo",
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       kind,
				Name:       "kata-demo-owner",
				UID:        uid,
				Controller: &ctrl,
			}},
		},
	}
}

func newAdoptReconciler(t *testing.T, orch orchestrator.Orchestrator, cr *unstructured.Unstructured, pod *corev1.Pod) *Reconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "Migration"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "MigrationList"}, &unstructured.UnstructuredList{})
	dyn := fakedyn.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		MigrationGVR: "MigrationList",
		// createAdoptionPod writes Pods through the dynamic client; the
		// pod list kind must be registered so tests can List them back.
		{Group: "", Version: "v1", Resource: "pods"}: "PodList",
	}, cr)
	kube := fakekube.NewSimpleClientset(pod)
	rec := NewReconciler(dyn, kube, orch, nil)
	rec.AllowedImage = "localhost/katamaran:dev"
	rec.PollInterval = 10 * time.Millisecond
	rec.StatusTimeout = 1 * time.Second
	rec.Discoverer = &fakeDiscoverer{podNode: "worker-a", nodeIP: "10.0.0.20"}
	return rec
}

// On migration success with adoptVM, the source-pod controller must be
// marked pending so the webhook denies replacement pods. This mark must
// happen even when sourceCleanup=none: the source container is killed
// when QEMU pauses, so the controller will otherwise spawn a replacement
// to refill its replica count. Regression: the mark used to live inside
// the sourceCleanup!=none branch and never ran for sourceCleanup=none.
func TestReconciler_MarksPendingWhenSourceCleanupNone(t *testing.T) {
	const rsUID types.UID = "rs-uid-none"
	for _, cleanup := range []string{"none", ""} {
		t.Run("cleanup="+cleanup, func(t *testing.T) {
			updates := make(chan orchestrator.StatusUpdate, 1)
			updates <- orchestrator.StatusUpdate{ID: "id-none", Phase: orchestrator.PhaseSucceeded}
			close(updates)
			orch := &fakeOrch{applyID: "id-none", updates: updates}
			rec := newAdoptReconciler(t, orch, adoptCR("m-none", cleanup), sourcePodOwnedBy("ReplicaSet", rsUID))

			rec.dispatch(context.Background(), types.NamespacedName{Namespace: "default", Name: "m-none"}, adoptCR("m-none", cleanup))

			if got := rec.pending.MigrationFor(rsUID); got != "id-none" {
				t.Fatalf("pending mark for %s = %q, want id-none (mark must run independently of sourceCleanup)", rsUID, got)
			}
		})
	}
}

// Non-managed owner kinds (e.g. a bare ReplicationController, or no
// controller at all) must NOT be marked: only built-in workload
// controllers that auto-refill replicas are denied.
func TestReconciler_DoesNotMarkUnmanagedOwner(t *testing.T) {
	const uid types.UID = "rc-uid"
	updates := make(chan orchestrator.StatusUpdate, 1)
	updates <- orchestrator.StatusUpdate{ID: "id-rc", Phase: orchestrator.PhaseSucceeded}
	close(updates)
	orch := &fakeOrch{applyID: "id-rc", updates: updates}
	rec := newAdoptReconciler(t, orch, adoptCR("m-rc", "none"), sourcePodOwnedBy("ReplicationController", uid))

	rec.dispatch(context.Background(), types.NamespacedName{Namespace: "default", Name: "m-rc"}, adoptCR("m-rc", "none"))

	if got := rec.pending.MigrationFor(uid); got != "" {
		t.Fatalf("unmanaged owner %s was marked %q, want unmarked", uid, got)
	}
}

// With adoptVM and no spec.destNode (auto-select), the adoption pod must
// still be created: the dest node is resolved from the dest Job's
// scheduled pod. Regression: the node resolution inside native.Apply only
// mutates its local Request copy, so the reconciler used to see an empty
// DestNode and silently skip adoption while keeping the webhook's
// pending mark active, shrinking the workload by one replica.
func TestReconciler_AdoptVM_AutoSelectResolvesDestNode(t *testing.T) {
	const rsUID types.UID = "rs-uid-autoselect"
	const migID = "id-adopt1"
	updates := make(chan orchestrator.StatusUpdate, 1)
	updates <- orchestrator.StatusUpdate{ID: migID, Phase: orchestrator.PhaseSucceeded}
	close(updates)
	orch := &fakeOrch{applyID: migID, updates: updates}
	rec := newAdoptReconciler(t, orch, adoptCR("m-auto", ""), sourcePodOwnedBy("ReplicaSet", rsUID))

	destPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: orchestrator.DefaultJobNamespace,
			Name:      "katamaran-dest-" + migID + "-abcde",
			Labels:    map[string]string{"batch.kubernetes.io/job-name": orchestrator.DestJobName(migID)},
		},
		Spec: corev1.PodSpec{NodeName: "worker-b"},
	}
	if _, err := rec.Kube.CoreV1().Pods(orchestrator.DefaultJobNamespace).Create(context.Background(), destPod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed dest job pod: %v", err)
	}

	savedDelay := adoptionVMConfigDelay
	adoptionVMConfigDelay = time.Millisecond
	t.Cleanup(func() { adoptionVMConfigDelay = savedDelay })

	cr := adoptCR("m-auto", "")
	rec.dispatch(context.Background(), types.NamespacedName{Namespace: "default", Name: "m-auto"}, cr)

	if got := rec.pending.MigrationFor(rsUID); got != migID {
		t.Fatalf("pending mark for %s = %q, want %q", rsUID, got, migID)
	}
	// createAdoptionPod goes through the dynamic client, so list its
	// objects from there (the fake kube clientset is a separate store).
	podGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	list, err := rec.Dynamic.Resource(podGVR).Namespace("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list adoption pods: %v", err)
	}
	var adopted *unstructured.Unstructured
	for i := range list.Items {
		if strings.HasPrefix(list.Items[i].GetName(), "adopted-") {
			adopted = &list.Items[i]
			break
		}
	}
	if adopted == nil {
		t.Fatalf("no adoption pod created; pods=%d", len(list.Items))
	}
	node, _, _ := unstructured.NestedString(adopted.Object, "spec", "nodeName")
	if node != "worker-b" {
		t.Fatalf("adoption pod scheduled on %q, want worker-b", node)
	}
}

// When the source pod is already gone (lookup fails), the adoption-pending
// mark must be skipped without panicking and the migration still reports
// success. Pins the failure path so it stays a logged no-op rather than a
// silent or crashing one.
func TestReconciler_AdoptVM_MissingSourcePodSkipsPendingMark(t *testing.T) {
	const rsUID types.UID = "rs-uid-missing"
	updates := make(chan orchestrator.StatusUpdate, 1)
	updates <- orchestrator.StatusUpdate{ID: "id-missing", Phase: orchestrator.PhaseSucceeded}
	close(updates)
	orch := &fakeOrch{applyID: "id-missing", updates: updates}
	cr := adoptCR("m-missing", "none")
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "Migration"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "MigrationList"}, &unstructured.UnstructuredList{})
	dyn := fakedyn.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		MigrationGVR: "MigrationList",
	}, cr)
	// No pod seeded: the source-pod Get in handleMigrationOutcome fails.
	kube := fakekube.NewSimpleClientset()
	rec := NewReconciler(dyn, kube, orch, nil)
	rec.AllowedImage = "localhost/katamaran:dev"
	rec.PollInterval = 10 * time.Millisecond
	rec.StatusTimeout = 1 * time.Second
	rec.Discoverer = &fakeDiscoverer{podNode: "worker-a", nodeIP: "10.0.0.20"}

	rec.dispatch(context.Background(), types.NamespacedName{Namespace: "default", Name: "m-missing"}, cr)

	if got := rec.pending.MigrationFor(rsUID); got != "" {
		t.Fatalf("pending mark for %s = %q after failed source-pod lookup, want unmarked", rsUID, got)
	}
}

func TestCreateAdoptionPod_PreservesWorkloadLabels(t *testing.T) {
	for _, captured := range []bool{false, true} {
		t.Run(strconv.FormatBool(captured), func(t *testing.T) {
			src := sourcePodOwnedBy("ReplicaSet", "rs-labels")
			src.Labels = map[string]string{
				"app.kubernetes.io/name":      "nginx",
				"app.kubernetes.io/component": "web",
				"katamaran.io/source-pod":     "original-pod",
				"pod-template-hash":           "abc123",
			}
			dyn := fakedyn.NewSimpleDynamicClient(runtime.NewScheme())
			r := NewReconciler(dyn, fakekube.NewSimpleClientset(src, &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "katamaran-adopted"}, Handler: "katamaran-adopted"}), &fakeOrch{}, nil)
			r.pending.Mark("rs-labels", "migration-labels")
			req := orchestrator.Request{SourcePod: &orchestrator.PodRef{Namespace: src.Namespace, Name: src.Name}}
			var labels map[string]string
			var refs []metav1.OwnerReference
			if captured {
				labels, refs = src.Labels, src.OwnerReferences
			}
			if err := r.createAdoptionPod(context.Background(), req, "adopted-labels", "worker-b", labels, refs); err != nil {
				t.Fatal(err)
			}
			podGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
			created, err := dyn.Resource(podGVR).Namespace(src.Namespace).Get(context.Background(), "adopted-labels", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for key, want := range src.Labels {
				if got := created.GetLabels()[key]; got != want {
					t.Errorf("label %s = %q, want %q", key, got, want)
				}
			}
			var pod corev1.Pod
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(created.Object, &pod); err != nil {
				t.Fatal(err)
			}
			if reason := r.ShouldDenyPodCreateForUser(&pod, DefaultAdoptionCreatorUser); reason != "" {
				t.Errorf("adoption pod denied: %s", reason)
			}
			// pause ships no USER; the adoption pod must carry the
			// non-root floor so kubelet cannot run it as root.
			if pod.Spec.SecurityContext == nil || pod.Spec.SecurityContext.RunAsNonRoot == nil || !*pod.Spec.SecurityContext.RunAsNonRoot || pod.Spec.SecurityContext.SeccompProfile == nil || pod.Spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Errorf("adoption pod securityContext not hardened: %+v", pod.Spec.SecurityContext)
			}
			if len(pod.Spec.Containers) != 1 {
				t.Fatalf("adoption pod containers = %d, want 1", len(pod.Spec.Containers))
			}
			c := pod.Spec.Containers[0]
			if len(c.Resources.Requests) == 0 || len(c.Resources.Limits) == 0 {
				t.Errorf("adoption pod container resources not set: %+v", c.Resources)
			}
			if c.SecurityContext == nil || c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation || c.SecurityContext.Capabilities == nil || len(c.SecurityContext.Capabilities.Drop) != 1 || c.SecurityContext.Capabilities.Drop[0] != "ALL" {
				t.Errorf("adoption pod container securityContext not hardened: %+v", c.SecurityContext)
			}
			// pause never calls the apiserver and its image must be
			// digest-pinned like scripts/manifests/pod-*.yaml.
			if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
				t.Errorf("adoption pod must not automount a service account token")
			}
			if !strings.Contains(c.Image, "@sha256:") {
				t.Errorf("adoption pod image %q is not digest-pinned", c.Image)
			}
			if pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != "katamaran-adopted" {
				t.Errorf("adoption pod runtimeClassName = %v, want katamaran-adopted (RuntimeClass installed)", pod.Spec.RuntimeClassName)
			}
		})
	}
}

// Without the opt-in katamaran-adopted RuntimeClass (INSTALL.md never
// installs it), createAdoptionPod must fall back to kata-qemu instead
// of referencing a RuntimeClass that can never resolve — the pod would
// otherwise sit Pending and the migrated VM dies with the dest Job.
func TestCreateAdoptionPod_FallsBackToKataQemuWithoutRuntimeClass(t *testing.T) {
	src := sourcePodOwnedBy("ReplicaSet", "rs-fallback")
	dyn := fakedyn.NewSimpleDynamicClient(runtime.NewScheme())
	r := NewReconciler(dyn, fakekube.NewSimpleClientset(src), &fakeOrch{}, nil)
	req := orchestrator.Request{SourcePod: &orchestrator.PodRef{Namespace: src.Namespace, Name: src.Name}}
	if err := r.createAdoptionPod(context.Background(), req, "adopted-fallback", "worker-b", src.Labels, src.OwnerReferences); err != nil {
		t.Fatal(err)
	}
	podGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	created, err := dyn.Resource(podGVR).Namespace(src.Namespace).Get(context.Background(), "adopted-fallback", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var pod corev1.Pod
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(created.Object, &pod); err != nil {
		t.Fatal(err)
	}
	if pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != "kata-qemu" {
		t.Errorf("adoption pod runtimeClassName = %v, want kata-qemu fallback", pod.Spec.RuntimeClassName)
	}
}

// sourceCleanup=delete deletes the source pod before createAdoptionPod
// runs, so the adoption pod's label/owner inheritance must come from the
// pre-cleanup lookup in handleMigrationOutcome. Regression: inheritance
// used to re-fetch the pod after deletion, always hit NotFound on this
// path, and silently produced adoption pods the ReplicaSet did not own
// (defeating Strategy A part 1 for every delete/orphan migration).
func TestReconciler_AdoptVM_DeleteCleanupInheritsLabels(t *testing.T) {
	const rsUID types.UID = "rs-uid-inherit"
	const migID = "id-inherit"
	updates := make(chan orchestrator.StatusUpdate, 1)
	updates <- orchestrator.StatusUpdate{ID: migID, Phase: orchestrator.PhaseSucceeded}
	close(updates)
	orch := &fakeOrch{applyID: migID, updates: updates}

	pod := sourcePodOwnedBy("ReplicaSet", rsUID)
	pod.Labels = map[string]string{"app": "kata-demo", "pod-template-hash": "abc123"}
	disc := &fakeDiscoverer{podNode: "worker-a", nodeIP: "10.0.0.20"}
	cr := adoptCR("m-inherit", "delete")
	// Pin an explicit dest node so the adoption path skips auto-select
	// resolution (this test exercises inheritance, not node discovery).
	_ = unstructured.SetNestedField(cr.Object, "worker-b", "spec", "destNode")
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "Migration"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "MigrationList"}, &unstructured.UnstructuredList{})
	dyn := fakedyn.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		MigrationGVR: "MigrationList",
		{Group: "", Version: "v1", Resource: "pods"}: "PodList",
	}, cr)
	kube := fakekube.NewSimpleClientset(pod)
	rec := NewReconciler(dyn, kube, orch, disc)
	rec.AllowedImage = "localhost/katamaran:dev"
	rec.PollInterval = 10 * time.Millisecond
	rec.StatusTimeout = 1 * time.Second

	savedDelay := adoptionVMConfigDelay
	adoptionVMConfigDelay = time.Millisecond
	t.Cleanup(func() { adoptionVMConfigDelay = savedDelay })

	rec.dispatch(context.Background(), types.NamespacedName{Namespace: "default", Name: "m-inherit"}, cr)

	if deleted := disc.deletedPodsSnapshot(); len(deleted) != 1 || deleted[0] != "default/kata-demo" {
		t.Fatalf("deleted pods = %v, want [default/kata-demo]; cleanup must run before adoption for this regression", deleted)
	}
	podGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	list, err := rec.Dynamic.Resource(podGVR).Namespace("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list adoption pods: %v", err)
	}
	var adopted *unstructured.Unstructured
	for i := range list.Items {
		if strings.HasPrefix(list.Items[i].GetName(), "adopted-") {
			adopted = &list.Items[i]
			break
		}
	}
	if adopted == nil {
		t.Fatalf("no adoption pod created; pods=%d", len(list.Items))
	}
	for _, want := range []string{"app", "pod-template-hash"} {
		if got, _, _ := unstructured.NestedString(adopted.Object, "metadata", "labels", want); got == "" {
			t.Fatalf("adoption pod missing inherited label %q; metadata=%v", want, adopted.Object["metadata"])
		}
	}
	refs, found, _ := unstructured.NestedSlice(adopted.Object, "metadata", "ownerReferences")
	if !found || len(refs) == 0 {
		t.Fatalf("adoption pod has no ownerReferences; metadata=%v", adopted.Object["metadata"])
	}
}

// patchStatusRetry is the crash-recovery anchor for phase=Submitted: a lost
// write there re-dispatches duplicate Jobs against the same VM after a
// controller restart. It must retry transient failures to success, and give
// up with an error (not panic, not loop forever) once the budget runs out.
func TestPatchStatusRetry_RetriesTransientFailures(t *testing.T) {
	key := types.NamespacedName{Namespace: "default", Name: "m-retry"}
	cr := newMigrationCR("m-retry", nil, false, nil)
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)

	attempts := 0
	dyn.PrependReactor("*", "*", func(_ clienttesting.Action) (bool, runtime.Object, error) {
		attempts++
		if attempts < 3 {
			return true, nil, errors.New("synthetic patch failure")
		}
		return false, nil, nil // let the real client handle it
	})
	if err := rec.patchStatusRetry(context.Background(), key, "id-x", string(orchestrator.PhaseSubmitted), "msg", ""); err != nil {
		t.Fatalf("patchStatusRetry = %v, want success on attempt 3", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}

func TestPatchStatusRetry_ExhaustsBudget(t *testing.T) {
	key := types.NamespacedName{Namespace: "default", Name: "m-retry2"}
	cr := newMigrationCR("m-retry2", nil, false, nil)
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)

	savedBackoff := statusPatchBackoff
	statusPatchBackoff = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { statusPatchBackoff = savedBackoff })

	attempts := 0
	dyn.PrependReactor("*", "*", func(_ clienttesting.Action) (bool, runtime.Object, error) {
		attempts++
		return true, nil, errors.New("synthetic patch failure")
	})
	if err := rec.patchStatusRetry(context.Background(), key, "id-y", string(orchestrator.PhaseFailed), "msg", ""); err == nil {
		t.Fatal("patchStatusRetry = nil, want error after exhausting the retry budget")
	}
	if attempts != statusPatchAttempts {
		t.Fatalf("attempts = %d, want %d", attempts, statusPatchAttempts)
	}
}

func TestPatchFailedStatus_RetriesTransientFailures(t *testing.T) {
	key := types.NamespacedName{Namespace: "default", Name: "m-failretry"}
	cr := newMigrationCR("m-failretry", nil, false, nil)
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)

	savedBackoff := statusPatchBackoff
	statusPatchBackoff = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { statusPatchBackoff = savedBackoff })

	attempts := 0
	dyn.PrependReactor("*", "*", func(_ clienttesting.Action) (bool, runtime.Object, error) {
		attempts++
		if attempts < 3 {
			return true, nil, errors.New("synthetic patch failure")
		}
		return false, nil, nil // let the real client handle it
	})

	rec.patchFailedStatus(context.Background(), key, "id-fr", "dest job failed", "BackoffLimitExceeded")

	if attempts != 3 {
		t.Fatalf("patch attempts = %d, want 3", attempts)
	}
	got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m-failretry", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
	if phase != string(orchestrator.PhaseFailed) {
		t.Fatalf("status.phase = %q, want %q (the failed outcome must be persisted, not only logged)", phase, orchestrator.PhaseFailed)
	}
}

func TestRecover_StatusPatchRetriedUntilPersisted(t *testing.T) {
	jobID := "id-recov"
	cr := newMigrationCR("m-recov", []string{finalizerName}, false, map[string]any{
		"phase":       "transferring",
		"migrationID": jobID,
	})
	orch := &fakeOrch{}
	rec, dyn, _ := newReconcilerWithCR(t, orch, cr, completedDestJob(jobID))
	rec.PollInterval = time.Millisecond
	rec.StatusTimeout = 30 * time.Second

	savedBackoff := statusPatchBackoff
	statusPatchBackoff = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { statusPatchBackoff = savedBackoff })

	failed := 0
	dyn.PrependReactor("patch", "migrations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		a, ok := action.(clienttesting.PatchAction)
		if !ok || a.GetSubresource() != "status" {
			return false, nil, nil
		}
		failed++
		if failed < 3 {
			return true, nil, errors.New("synthetic patch failure")
		}
		return false, nil, nil
	})

	rec.recover(context.Background(), types.NamespacedName{Namespace: "default", Name: "m-recov"}, cr)

	if failed < 3 {
		t.Fatalf("status patch attempts = %d, want at least 3 (the first two must be retried)", failed)
	}
	got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m-recov", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	phase, _, _ := unstructured.NestedString(got.Object, "status", "phase")
	if phase != string(orchestrator.PhaseSucceeded) {
		t.Fatalf("status.phase = %q, want %q (recovered success must be persisted despite transient patch failures)", phase, orchestrator.PhaseSucceeded)
	}
}

// When every status patch attempt fails, the CR keeps its pre-migration
// phase while its Jobs are done, and the next controller restart recovers
// the migration as still running. The exhausted terminal write must be
// counted and logged with the migration key, not dropped on the floor as
// the discarded return value of the old call site.
func TestRecover_TerminalStatusPatchExhaustedIsCountedAndLogged(t *testing.T) {
	// Not parallel: asserts deltas on process-global expvar counters and
	// swaps the process-global default logger.
	jobID := "id-recov-exhausted"
	cr := newMigrationCR("m-recov-exhausted", []string{finalizerName}, false, map[string]any{
		"phase":       "transferring",
		"migrationID": jobID,
	})
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr, completedDestJob(jobID))
	rec.PollInterval = time.Millisecond
	rec.StatusTimeout = 30 * time.Second

	savedBackoff := statusPatchBackoff
	statusPatchBackoff = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { statusPatchBackoff = savedBackoff })

	dyn.PrependReactor("patch", "migrations", func(action clienttesting.Action) (bool, runtime.Object, error) {
		a, ok := action.(clienttesting.PatchAction)
		if !ok || a.GetSubresource() != "status" {
			return false, nil, nil
		}
		return true, nil, errors.New("synthetic patch failure")
	})

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	before := mTerminalPatchLost.Value()
	rec.recover(context.Background(), types.NamespacedName{Namespace: "default", Name: "m-recov-exhausted"}, cr)

	if delta := mTerminalPatchLost.Value() - before; delta != 1 {
		t.Fatalf("mTerminalPatchLost delta = %d, want 1 (one exhausted terminal write)", delta)
	}
	if !strings.Contains(logs.String(), "Terminal status patch exhausted") {
		t.Fatalf("exhausted terminal patch was not logged:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "m-recov-exhausted") {
		t.Fatalf("exhausted terminal patch log lacks the migration key:\n%s", logs.String())
	}
}

// Recovery after a controller restart must run the documented post-success
// side effects too: sourceCleanup=delete must delete the source pod even
// though the success was observed via Job inspection rather than the watch.
func TestReconciler_RecoverFromDestComplete_RunsSourceCleanup(t *testing.T) {
	cr := newMigrationCR("m3-cleanup", []string{finalizerName}, false, map[string]any{
		"phase":       "transferring",
		"migrationID": "id-m3c",
	})
	// Patch in sourceCleanup=delete on top of the base CR spec.
	_ = unstructured.SetNestedField(cr.Object, "delete", "spec", "sourceCleanup")

	disc := &fakeDiscoverer{}
	rec, _, _ := func() (*Reconciler, dynamic.Interface, *fakekube.Clientset) {
		scheme := runtime.NewScheme()
		scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "Migration"}, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "MigrationList"}, &unstructured.UnstructuredList{})
		dyn := fakedyn.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
			MigrationGVR: "MigrationList",
		}, cr)
		destJob := completedDestJob("id-m3c")
		kube := fakekube.NewSimpleClientset(&destJob)
		rec := NewReconciler(dyn, kube, &fakeOrch{}, disc)
		rec.PollInterval = 10 * time.Millisecond
		rec.StatusTimeout = 1 * time.Second
		return rec, dyn, kube
	}()

	if err := rec.reconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// Recovery runs in a goroutine; allow it a few ticks to converge.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		deleted := disc.deletedPodsSnapshot()
		if len(deleted) == 1 && deleted[0] == "default/kata-demo" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("recovery deleted pods %v, want [default/kata-demo]", disc.deletedPodsSnapshot())
}

func TestReconcileAll_FollowsListPagination(t *testing.T) {
	const perPage = 2
	names := []string{"m-a", "m-b", "m-c", "m-d", "m-e"}

	orch := &fakeOrch{}
	var seenContinues []string
	var seenLimits []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPatch {
			_ = json.NewEncoder(w).Encode(newMigrationCR("deleted", nil, true, nil))
			return
		}
		if r.URL.Path != "/apis/katamaran.io/v1alpha1/migrations" {
			http.NotFound(w, r)
			return
		}
		var list unstructured.UnstructuredList
		list.SetGroupVersionKind(schema.GroupVersionKind{
			Group: "katamaran.io", Version: "v1alpha1", Kind: "MigrationList",
		})
		if rv := r.URL.Query().Get("resourceVersion"); rv != "" {
			t.Errorf("resourceVersion = %q, want empty for paginated lists", rv)
		}
		start := 0
		if c := r.URL.Query().Get("continue"); c != "" {
			var err error
			start, err = strconv.Atoi(c)
			if err != nil || start < 0 || start > len(names) {
				http.Error(w, "invalid continuation token", http.StatusBadRequest)
				return
			}
			seenContinues = append(seenContinues, c)
		}
		if l := r.URL.Query().Get("limit"); l != "" {
			n, _ := strconv.ParseInt(l, 10, 64)
			seenLimits = append(seenLimits, n)
		}
		end := min(start+perPage, len(names))
		for _, name := range names[start:end] {
			list.Items = append(list.Items, *newMigrationCR(name, []string{finalizerName}, true, map[string]any{"phase": "succeeded", "migrationID": name}))
		}
		if end < len(names) {
			list.SetContinue(strconv.Itoa(end))
		}
		_ = json.NewEncoder(w).Encode(&list)
	}))
	t.Cleanup(srv.Close)

	dyn, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatalf("dynamic client: %v", err)
	}
	rec := NewReconciler(dyn, nil, orch, nil)
	if err := rec.reconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcileAll: %v", err)
	}
	srv.Close()
	var stopped []string
	for _, call := range orch.callsFor("Stop") {
		stopped = append(stopped, call.id)
	}
	if !slices.Equal(stopped, names) {
		t.Errorf("stopped = %v, want %v", stopped, names)
	}

	if len(seenLimits) != 3 {
		t.Fatalf("requests carrying a Limit = %d, want 3", len(seenLimits))
	}
	for _, l := range seenLimits {
		if l != reconcilePageSize {
			t.Errorf("list Limit = %d, want %d", l, reconcilePageSize)
		}
	}
	if len(seenContinues) != 2 {
		t.Errorf("continue tokens threaded across pages = %d (%v), want 2", len(seenContinues), seenContinues)
	}
}

func TestReconciler_RecoverFromDestComplete_CleanupPinsPersistedSourceUID(t *testing.T) {
	cr := newMigrationCR("m3-cleanup-uid", []string{finalizerName}, false, map[string]any{
		"phase":        "transferring",
		"migrationID":  "id-m3uid",
		"sourcePodUID": "uid-original",
	})
	_ = unstructured.SetNestedField(cr.Object, "delete", "spec", "sourceCleanup")

	disc := &fakeDiscoverer{}
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "Migration"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "katamaran.io", Version: "v1alpha1", Kind: "MigrationList"}, &unstructured.UnstructuredList{})
	dyn := fakedyn.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		MigrationGVR: "MigrationList",
	}, cr)
	destJob := completedDestJob("id-m3uid")
	kube := fakekube.NewSimpleClientset(&destJob)
	rec := NewReconciler(dyn, kube, &fakeOrch{}, disc)
	rec.PollInterval = 10 * time.Millisecond
	rec.StatusTimeout = 1 * time.Second

	if err := rec.reconcileAll(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		deleted := disc.deletedPodsSnapshot()
		if len(deleted) == 1 {
			if deleted[0] != "default/kata-demo@uid-original" {
				t.Fatalf("recovery deleted %v, want [default/kata-demo@uid-original]", deleted)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("recovery deleted pods %v, want [default/kata-demo@uid-original]", disc.deletedPodsSnapshot())
}

func TestAddFinalizer_RerunDoesNotDuplicate(t *testing.T) {
	cr := newMigrationCR("m-fin", nil, false, nil)
	rec, dyn, _ := newReconcilerWithCR(t, &fakeOrch{}, cr)
	obj := cr.DeepCopy()
	obj.SetFinalizers([]string{finalizerName})
	if err := rec.addFinalizer(context.Background(), obj); err != nil {
		t.Fatalf("addFinalizer already-present: %v", err)
	}
	for range 2 {
		if err := rec.addFinalizer(context.Background(), cr); err != nil {
			t.Fatalf("addFinalizer rerun: %v", err)
		}
	}
	got, err := dyn.Resource(MigrationGVR).Namespace("default").Get(context.Background(), "m-fin", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, f := range got.GetFinalizers() {
		if f == finalizerName {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("finalizer %q count = %d, want exactly 1 (finalizers=%v)", finalizerName, count, got.GetFinalizers())
	}
}
