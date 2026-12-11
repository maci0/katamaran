package controller

import (
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/adopt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// FuzzShouldDenyPodCreate drives fuzzed Pod labels/annotations,
// ownerReferences, and creator usernames through
// ShouldDenyPodCreateForUser — the webhook's authorization decision
// (also reachable via mgr.HandleAdmit, fuzzed there only with an
// empty pending registry, so the deny/bypass branches below were
// previously unexercised by any fuzz target). The adoption-pod
// bypass is the security-critical logic: it must trigger ONLY for
// the apiserver-authenticated katamaran-mgr ServiceAccount on an
// adoption-shaped pod (adopted-vm label, or katamaran-adopted
// RuntimeClassName plus a non-empty adopted-sandbox-id annotation).
// Labels/annotations are caller-controlled, so a pod that denies
// only when a fuzzed label/annotation/runtimeClass matches shape —
// from any other creator — is a bypass bug. Invariants, restated
// independently of isAdoptionShapedPod: never panics; a deny means
// some ownerRef is a controller of a managed kind whose UID is
// marked pending AND the bypass did not legitimately apply
// (creator != mgr SA, or pod not adoption-shaped); an allow on a
// pod with a marked managed controller-ref means the bypass
// legitimately applied.
func FuzzShouldDenyPodCreate(f *testing.F) {
	const (
		pendingUID = "rs-pending"
		pendingMig = "mig-pending"
	)
	seeds := []struct {
		labelValue, runtimeClass, sandboxAnnot, ownerKind, creator string
		marked                                                     bool
		controllerSet                                              bool
	}{
		{"adopted-vm", "", "", "ReplicaSet", DefaultAdoptionCreatorUser, true, true},
		{"adopted-vm", "", "", "ReplicaSet", "alice", true, true},
		{"", "katamaran-adopted", "sb-1", "ReplicaSet", DefaultAdoptionCreatorUser, true, true},
		{"", "katamaran-adopted", "sb-1", "ReplicaSet", "system:serviceaccount:default:attacker", true, true},
		{"", "katamaran-adopted", "", "ReplicaSet", DefaultAdoptionCreatorUser, true, true},
		{"", "", "", "ReplicaSet", "", true, true},
		{"", "", "", "ReplicaSet", "", false, true},
		{"other", "kata", "sb-1", "StatefulSet", DefaultAdoptionCreatorUser, true, true},
		{"adopted-vm", "", "", "FooController", "alice", true, true},
		{"", "", "", "Job", "", true, false},
		{"", "", "", "", "", true, true},
	}
	for _, s := range seeds {
		f.Add(s.labelValue, s.runtimeClass, s.sandboxAnnot, s.ownerKind, s.creator, s.marked, s.controllerSet)
	}

	f.Fuzz(func(t *testing.T, labelValue, runtimeClass, sandboxAnnot, ownerKind, creator string, marked, controllerSet bool) {
		getBool := func() *bool {
			if !controllerSet {
				return nil
			}
			b := true
			return &b
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					"app.kubernetes.io/component": labelValue,
				},
				Annotations: map[string]string{
					adopt.SandboxIDAnnotation: sandboxAnnot,
				},
				OwnerReferences: []metav1.OwnerReference{
					{Kind: ownerKind, UID: types.UID(pendingUID), Controller: getBool()},
					{Kind: "ReplicaSet", UID: "rs-unmarked", Controller: getBool()},
				},
			},
		}
		if runtimeClass != "" {
			pod.Spec.RuntimeClassName = &runtimeClass
		}

		r := &Reconciler{pending: newPendingAdoptionRegistry()}
		if marked {
			r.pending.Mark(types.UID(pendingUID), pendingMig)
		}

		// Independent restatement of the bypass shape (do not call
		// isAdoptionShapedPod — a fuzz harness that mirrors the code
		// under test cannot catch the code diverging from intent).
		adoptionShaped := pod.Labels["app.kubernetes.io/component"] == "adopted-vm" ||
			(pod.Spec.RuntimeClassName != nil && *pod.Spec.RuntimeClassName == "katamaran-adopted" &&
				pod.Annotations[adopt.SandboxIDAnnotation] != "")
		mgrCreator := creator == DefaultAdoptionCreatorUser

		deny := r.ShouldDenyPodCreateForUser(pod, creator) // must not panic

		hasPendingCtlRef := false
		if marked && controllerSet {
			for _, o := range pod.OwnerReferences {
				if o.UID == types.UID(pendingUID) && o.Controller != nil && *o.Controller && isManagedPodControllerKind(o.Kind) {
					hasPendingCtlRef = true
				}
			}
		}

		if deny != "" {
			// Denied: there must be a marked managed controller-ref
			// to justify it, and the bypass must not have applied.
			if !hasPendingCtlRef {
				t.Fatalf("denied (%q) with no marked managed controller-ref: pod=%+v marked=%v", deny, pod.OwnerReferences, marked)
			}
			if mgrCreator && adoptionShaped {
				t.Fatalf("denied adoption pod from mgr SA despite bypass conditions (%q)", deny)
			}
			if !strings.Contains(deny, pendingMig) {
				t.Fatalf("deny reason %q omits pending migration ID %q", deny, pendingMig)
			}
			return
		}

		// Allowed: if a marked managed controller-ref is present,
		// only the legitimate bypass may explain it — mgr-SA creator
		// AND adoption-shaped pod. Any other allow is the bypass
		// firing on caller-controlled markers alone.
		if hasPendingCtlRef && !(mgrCreator && adoptionShaped) {
			t.Fatalf("allowed pod with marked managed controller-ref without legitimate bypass: creator=%q shaped=%v label=%q rc=%q annot=%q kind=%q marked=%v ctrl=%v",
				creator, adoptionShaped, labelValue, runtimeClass, sandboxAnnot, ownerKind, marked, controllerSet)
		}
	})
}
