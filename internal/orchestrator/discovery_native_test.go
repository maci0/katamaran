package orchestrator

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestNativeDiscoverer_ListKataPods(t *testing.T) {
	t.Parallel()
	kata := "kata-qemu"
	runc := "runc"
	cs := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "vm-a"},
			Spec:       corev1.PodSpec{RuntimeClassName: &kata, NodeName: "n1"},
			Status:     corev1.PodStatus{PodIP: "10.0.0.5"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "non-kata"},
			Spec:       corev1.PodSpec{RuntimeClassName: &runc, NodeName: "n1"},
			Status:     corev1.PodStatus{PodIP: "10.0.0.6"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "vm-b"},
			Spec:       corev1.PodSpec{RuntimeClassName: &kata, NodeName: "n2"},
			Status:     corev1.PodStatus{PodIP: "10.0.0.7"},
		},
	)
	got, err := (&nativeDiscoverer{client: cs}).ListKataPods(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The fake client ignores field selectors, so the server-side filter that
	// keeps a whole-cluster pod list off the wire has to be asserted on the
	// request itself rather than on which pods came back.
	var fieldSelector string
	for _, a := range cs.Actions() {
		la, ok := a.(clienttesting.ListAction)
		if ok && la.GetResource().Resource == "pods" {
			fieldSelector = la.GetListRestrictions().Fields.String()
		}
	}
	if fieldSelector != kataPodFieldSelector {
		t.Fatalf("pod list FieldSelector = %q, want %q", fieldSelector, kataPodFieldSelector)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 kata pods, got %d: %+v", len(got), got)
	}
	for _, p := range got {
		if p.Name == "non-kata" {
			t.Fatalf("non-kata pod leaked: %+v", p)
		}
	}
	// The List must be bounded to one page per request: asserted on the
	// request because the fake clientset ignores Limit.
	var limit int64
	for _, a := range cs.Actions() {
		if la, ok := a.(clienttesting.ListActionImpl); ok && la.GetResource().Resource == "pods" {
			limit = la.ListOptions.Limit
		}
	}
	if limit != discoverPageSize {
		t.Fatalf("pod list Limit = %d, want %d", limit, discoverPageSize)
	}
}

func TestNativeDiscoverer_ListKataNodes(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset(
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{"katacontainers.io/kata-runtime": "true"}},
			Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeHostName, Address: "n1"},
				{Type: corev1.NodeInternalIP, Address: "10.0.1.1"},
			}},
		},
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "n-no-label"},
			Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.1.99"}}},
		},
	)
	got, err := (&nativeDiscoverer{client: cs}).ListKataNodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "n1" || got[0].InternalIP != "10.0.1.1" {
		t.Fatalf("unexpected result: %+v", got)
	}
	var limit int64
	for _, a := range cs.Actions() {
		if la, ok := a.(clienttesting.ListActionImpl); ok && la.GetResource().Resource == "nodes" {
			limit = la.ListOptions.Limit
		}
	}
	if limit != discoverPageSize {
		t.Fatalf("node list Limit = %d, want %d", limit, discoverPageSize)
	}
}

func TestNativeDiscoverer_DeletePod(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "victim"},
	})
	d := &nativeDiscoverer{client: cs}
	if err := d.DeletePod(context.Background(), PodRef{Namespace: "default", Name: "victim"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CoreV1().Pods("default").Get(context.Background(), "victim", metav1.GetOptions{}); err == nil {
		t.Fatal("pod should be deleted")
	}
}

func TestNativeDiscoverer_OrphanAndDeletePod(t *testing.T) {
	t.Parallel()
	trueVal := true
	cs := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "owned-pod",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "ReplicaSet",
				Name:       "my-rs-abc123",
				UID:        "fake-uid",
				Controller: &trueVal,
			}},
		},
	})
	var patchBody string
	cs.PrependReactor("patch", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		pa := action.(clienttesting.PatchAction)
		patchBody = string(pa.GetPatch())
		return false, nil, nil // fall through to the default reactor
	})
	d := &nativeDiscoverer{client: cs}
	if err := d.OrphanAndDeletePod(context.Background(), PodRef{Namespace: "default", Name: "owned-pod"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CoreV1().Pods("default").Get(context.Background(), "owned-pod", metav1.GetOptions{}); err == nil {
		t.Fatal("pod should be deleted after orphan+delete")
	}
	// Deleting alone is not the contract: ownerReferences must be nulled via
	// a merge patch first, or the parent controller reschedules the pod.
	if patchBody != `{"metadata":{"ownerReferences":null}}` {
		t.Fatalf("orphan merge patch = %q, want ownerReferences null", patchBody)
	}
}

func TestNativeDiscoverer_OrphanAndDeletePod_NoOwner(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "bare-pod"},
	})
	d := &nativeDiscoverer{client: cs}
	if err := d.OrphanAndDeletePod(context.Background(), PodRef{Namespace: "default", Name: "bare-pod"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CoreV1().Pods("default").Get(context.Background(), "bare-pod", metav1.GetOptions{}); err == nil {
		t.Fatal("bare pod should be deleted")
	}
}

func TestNativeDiscoverer_DeletePod_NotFound(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset()
	d := &nativeDiscoverer{client: cs}
	// Delete is rerun-safe: a reconcile retry after a partial cleanup
	// (pod already gone) converges instead of erroring.
	if err := d.DeletePod(context.Background(), PodRef{Namespace: "default", Name: "missing"}); err != nil {
		t.Fatalf("DeletePod missing: %v", err)
	}
	if err := d.OrphanAndDeletePod(context.Background(), PodRef{Namespace: "default", Name: "missing"}); err != nil {
		t.Fatalf("OrphanAndDeletePod missing: %v", err)
	}
}

// TestNativeDiscoverer_DeletePod_RerunSameState pins run-twice equality:
// deleting then deleting again leaves the same (gone) state.
func TestNativeDiscoverer_DeletePod_RerunSameState(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "vm"},
	})
	d := &nativeDiscoverer{client: cs}
	for range 2 {
		if err := d.DeletePod(context.Background(), PodRef{Namespace: "default", Name: "vm"}); err != nil {
			t.Fatalf("DeletePod rerun: %v", err)
		}
		if err := d.OrphanAndDeletePod(context.Background(), PodRef{Namespace: "default", Name: "vm"}); err != nil {
			t.Fatalf("OrphanAndDeletePod rerun: %v", err)
		}
	}
	if _, err := cs.CoreV1().Pods("default").Get(context.Background(), "vm", metav1.GetOptions{}); err == nil {
		t.Fatal("pod should be deleted")
	}
}

// TestNativeDiscoverer_DeletePod_ReplacementPodSurvives pins the rerun
// hazard: after the migrated pod is deleted and a replacement pod reuses
// the name, a replayed cleanup (controller restart recovery re-running
// handleMigrationOutcome) must not delete the replacement. The UID is the
// identity the migration captured at dispatch; a different UID is a
// different pod.
func TestNativeDiscoverer_DeletePod_ReplacementPodSurvives(t *testing.T) {
	t.Parallel()
	stale := PodRef{Namespace: "default", Name: "vm", UID: "uid-original"}
	replacement := metav1.ObjectMeta{Namespace: "default", Name: "vm", UID: "uid-replacement"}
	cs := fake.NewSimpleClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "vm", UID: "uid-original"}})
	d := &nativeDiscoverer{client: cs}
	if err := d.DeletePod(context.Background(), stale); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CoreV1().Pods("default").Create(context.Background(), &corev1.Pod{ObjectMeta: replacement}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := d.DeletePod(context.Background(), stale); err != nil {
		t.Fatal(err)
	}
	if err := d.OrphanAndDeletePod(context.Background(), stale); err != nil {
		t.Fatal(err)
	}
	got, err := cs.CoreV1().Pods("default").Get(context.Background(), "vm", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("replacement pod must survive replayed cleanup: %v", err)
	}
	if got.UID != "uid-replacement" {
		t.Fatalf("replacement pod UID = %q, want uid-replacement", got.UID)
	}
}

// TestNativeDiscoverer_LookupSourcePodScheduling covers the constraint copy that the
// auto-selected-dest path relies on (reconciler dispatch → native.Apply):
// the source pod's nodeSelector and tolerations must be surfaced so the
// dest Job lands on the same kind of node. An empty result here would
// silently schedule migrations onto non-kata nodes.
func TestNativeDiscoverer_LookupSourcePodScheduling(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "src"},
		Spec: corev1.PodSpec{
			NodeSelector: map[string]string{"katamaran.io/enabled": "true"},
			Tolerations: []corev1.Toleration{{
				Key:      "katamaran",
				Operator: corev1.TolerationOpExists,
				Effect:   corev1.TaintEffectNoSchedule,
			}},
		},
	})
	d := &nativeDiscoverer{client: cs}

	src, err := d.LookupSourcePod(context.Background(), "default", "src")
	if err != nil {
		t.Fatalf("LookupSourcePod: %v", err)
	}
	sched := src.PodScheduling
	if len(sched.NodeSelector) != 1 || sched.NodeSelector["katamaran.io/enabled"] != "true" {
		t.Fatalf("NodeSelector = %v, want katamaran.io/enabled=true", sched.NodeSelector)
	}
	if len(sched.Tolerations) != 1 || sched.Tolerations[0].Key != "katamaran" || sched.Tolerations[0].Operator != corev1.TolerationOpExists {
		t.Fatalf("Tolerations = %+v, want source toleration copied", sched.Tolerations)
	}

	if _, err := d.LookupSourcePod(context.Background(), "default", "missing"); err == nil {
		t.Fatal("expected error for missing pod")
	}
}

func TestNativeDiscoverer_LookupErrors(t *testing.T) {
	t.Parallel()
	pending := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pending"},
		Spec:       corev1.PodSpec{}, // NodeName empty
	}
	cs := fake.NewSimpleClientset(pending)
	d := &nativeDiscoverer{client: cs}
	if _, err := d.LookupPodNode(context.Background(), "default", "pending"); err == nil {
		t.Fatal("expected error for pending pod with no nodeName")
	}
	if _, err := d.LookupNodeInternalIP(context.Background(), "missing"); err == nil {
		t.Fatal("expected error for missing node")
	}
}

// NFD spellings of NFC apiserver object names must resolve: the
// discoverer canonicalizes lookup keys, so a caller that skipped the
// controller-side NFC step still finds the object instead of missing
// the Get by byte equality.
func TestNativeDiscoverer_NFDNamesResolve(t *testing.T) {
	t.Parallel()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "caf\u00e9-node"},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "caf\u00e9-ns", Name: "caf\u00e9-pod"},
		Spec:       corev1.PodSpec{NodeName: "caf\u00e9-node"},
	}
	d := &nativeDiscoverer{client: fake.NewSimpleClientset(node, pod)}
	ip, err := d.LookupNodeInternalIP(context.Background(), "cafe\u0301-node")
	if err != nil || ip != "10.0.0.1" {
		t.Fatalf("NFD node lookup = %q, %v; want 10.0.0.1, nil", ip, err)
	}
	got, err := d.LookupPodNode(context.Background(), "cafe\u0301-ns", "cafe\u0301-pod")
	if err != nil || got != "caf\u00e9-node" {
		t.Fatalf("NFD pod lookup = %q, %v; want NFC node, nil", got, err)
	}
	info, err := d.LookupSourcePod(context.Background(), "cafe\u0301-ns", "cafe\u0301-pod")
	if err != nil || info.Node != "caf\u00e9-node" {
		t.Fatalf("NFD source-pod lookup = %+v, %v; want NFC node, nil", info, err)
	}
	if err := d.DeletePod(context.Background(), PodRef{Namespace: "cafe\u0301-ns", Name: "cafe\u0301-pod"}); err != nil {
		t.Fatalf("NFD delete: %v", err)
	}
	if _, err := d.LookupPodNode(context.Background(), "caf\u00e9-ns", "caf\u00e9-pod"); err == nil {
		t.Fatal("pod gone after NFD delete, want error")
	}
}

// The byte cap reports its unit: a non-ASCII value over 512 bytes is
// rejected as a byte overrun, not silently counted in runes.
func TestValidateSafeArgValueByteCapUnit(t *testing.T) {
	t.Parallel()
	v := strings.Repeat("\u00e9", 300) // 300 runes, 600 bytes (NFC)
	err := ValidateSafeArgValue("field", v)
	if err == nil || !strings.Contains(err.Error(), "600 bytes") {
		t.Fatalf("err = %v, want byte-unit overrun", err)
	}
}
