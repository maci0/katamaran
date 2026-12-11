package controller

import (
	"sync"
	"time"

	"github.com/maci0/katamaran/internal/adopt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// pendingAdoption tracks the UID of a managed-pod controller
// (ReplicaSet, StatefulSet, DaemonSet, or Job) whose source pod is
// being migrated away as part of a Migration with adoptVM=true. While
// the entry is present, the validating webhook denies any new Pod
// whose controllerRef points at this controller, preventing it from
// spawning a fresh cold replacement during the window between the
// source pod failing/terminating and the adoption pod being created.
//
// Entries auto-expire after pendingAdoptionTTL so a crashing
// reconciler that fails to clear an entry doesn't block the RS
// indefinitely.
type pendingAdoption struct {
	migrationID string
	// markedAt is the in-process monotonic reading at Mark time; expiry
	// is measured as now.Sub(markedAt), never now.After(markedAt+TTL):
	// After/Before compare wall-clock readings and ignore the monotonic
	// clock, so an NTP step or manual clock change would expire the
	// entry early (a forward step lets the RS spawn a cold replacement
	// mid-adoption) or extend it by the step size (a backward step).
	// Sub uses the monotonic reading when both stamps carry one, which
	// production time.Now readings do; scripted replay clocks return
	// wall-only stamps on both sides, where Sub is still the correct
	// difference.
	markedAt time.Time
}

// pendingAdoptionTTL bounds how long a pending-adoption entry blocks
// RS replacements. Must outlive the slowest legitimate flow:
//
//	source pod orphan-delete → adoption pod create (~5s) → adoption
//	pod observed by RS informer → source pod fully terminated → RS
//	settles to desired replica count.
//
// Live tests on 1.35 with kata-deploy showed a ~30-45s window
// between Mark and RS quiescence (source termination is ~30s for a
// kata pod because virtiofsd / agent shutdown waits). Set the TTL
// well above that so the webhook keeps denying replacement attempts
// across the whole settle window. Cap chosen at 5 minutes: long
// enough that even pathological RS retry storms cannot slip
// through, short enough that a crashed reconciler doesn't wedge a
// Deployment forever.
const pendingAdoptionTTL = 5 * time.Minute

// pendingAdoptionRegistry is the data store the webhook consults. It
// is keyed by RS UID so the per-Pod webhook check is O(1).
//
// now is the clock expiry runs on. It defaults to time.Now so a run that
// replays a script can drive expiry from an injected clock instead of
// sleeping out the TTL; nothing else in the registry reads the wall clock.
type pendingAdoptionRegistry struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[types.UID]pendingAdoption
}

func newPendingAdoptionRegistry() *pendingAdoptionRegistry {
	return &pendingAdoptionRegistry{now: time.Now, entries: map[types.UID]pendingAdoption{}}
}

// Mark records that the RS identified by uid is in the source-deleted-
// adoption-pending window for the named migration. A duplicate Mark
// for the same uid with the same migration ID is a redelivery of the
// same adoption (a retried reconcile tick re-running the outcome):
// it must not restart the TTL, or repeated passes keep the webhook
// denying the owner's replacement pod forever. Only a Mark naming a
// different migration overwrites the entry and restarts the window.
func (p *pendingAdoptionRegistry) Mark(uid types.UID, migrationID string) {
	if uid == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Sweep expired entries here (the cold path: once per migration) so the
	// map doesn't accumulate stale entries for controllers that are never
	// re-queried. MigrationFor only prunes the single UID it reads, so a
	// reconciler that Marks and then crashes would otherwise leak forever.
	now := p.now()
	for k, e := range p.entries {
		if now.Sub(e.markedAt) > pendingAdoptionTTL {
			delete(p.entries, k)
		}
	}
	if prev, ok := p.entries[uid]; ok && prev.migrationID == migrationID {
		return // same adoption redelivered: keep the original window
	}
	p.entries[uid] = pendingAdoption{
		migrationID: migrationID,
		markedAt:    now,
	}
}

// MigrationFor returns the migration ID this RS is pending adoption
// for, or empty if no entry / expired. Expired entries are pruned
// here so the registry doesn't accumulate stale state.
func (p *pendingAdoptionRegistry) MigrationFor(uid types.UID) string {
	if uid == "" {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[uid]
	if !ok {
		return ""
	}
	// Live at exactly the TTL, lapsed after it: Sub keeps the same
	// strict boundary the old After(expiresAt) check had.
	if p.now().Sub(e.markedAt) > pendingAdoptionTTL {
		delete(p.entries, uid)
		return ""
	}
	return e.migrationID
}

// DefaultAdoptionCreatorUser is the apiserver-authenticated username
// of the shipped katamaran-mgr ServiceAccount
// (system:serviceaccount:<namespace>:<name>). Only this creator may
// use the adoption-pod bypass in ShouldDenyPodCreateForUser: the pod
// labels/annotations that shape an adoption pod are caller-supplied,
// so trusting them alone let any user who can create Pods in a
// namespace spoof the bypass and defeat the pending-adoption deny by
// adding one label. The username, by contrast, is set by the
// apiserver from the authenticated credential, not by the requester.
const DefaultAdoptionCreatorUser = "system:serviceaccount:kube-system:katamaran-mgr"

// adoptionCreatorUser returns the configured adoption-pod creator, or
// the shipped ServiceAccount when unset.
func (r *Reconciler) adoptionCreatorUser() string {
	if r.AdoptionCreatorUser != "" {
		return r.AdoptionCreatorUser
	}
	return DefaultAdoptionCreatorUser
}

// isAdoptionShapedPod reports whether pod carries the markers the
// controller stamps on its adoption pods. Necessary but not
// sufficient for the bypass: any caller can set these markers, so
// ShouldDenyPodCreateForUser additionally requires the creator check.
func isAdoptionShapedPod(pod *corev1.Pod) bool {
	return pod.Labels["app.kubernetes.io/component"] == "adopted-vm" ||
		(pod.Spec.RuntimeClassName != nil && *pod.Spec.RuntimeClassName == "katamaran-adopted" &&
			pod.Annotations[adopt.SandboxIDAnnotation] != "")
}

// ShouldDenyPodCreate is the webhook's decision function without
// request-creator context. It retains the deny logic but never grants
// the adoption bypass: with no authenticated creator to check, an
// adoption-shaped pod is judged on its ownerReferences like any other.
func (r *Reconciler) ShouldDenyPodCreate(pod *corev1.Pod) string {
	return r.ShouldDenyPodCreateForUser(pod, "")
}

// ShouldDenyPodCreateForUser returns a non-empty reason string when
// the pod must be denied, or "" when it should be allowed.
//
// Denies pods whose controllerRef points at a managed-pod controller
// (ReplicaSet, StatefulSet, DaemonSet, Job: any built-in workload
// controller that auto-creates replacement pods to keep its replica
// count) currently flagged in pendingAdoption. Bypasses
// adoption-shaped pods only when creator (the AdmissionReview
// UserInfo.Username) is the katamaran-mgr ServiceAccount: those are
// adoption pods created by the controller itself and inherit the
// source pod's ownerReferences (Strategy A part 1), so without this
// bypass the webhook would also deny the very pod that's supposed
// to fill the controller's replica count.
func (r *Reconciler) ShouldDenyPodCreateForUser(pod *corev1.Pod, creator string) string {
	if r == nil || r.pending == nil || pod == nil {
		return ""
	}
	if creator == r.adoptionCreatorUser() && isAdoptionShapedPod(pod) {
		return ""
	}
	for _, owner := range pod.OwnerReferences {
		if owner.Controller == nil || !*owner.Controller {
			continue
		}
		if !isManagedPodControllerKind(owner.Kind) {
			continue
		}
		if migID := r.pending.MigrationFor(owner.UID); migID != "" {
			return "katamaran migration " + migID + " in progress; " + owner.Kind + " pod replacement denied (adoption pod pending)"
		}
	}
	return ""
}

// isManagedPodControllerKind reports whether the supplied
// ownerReferences.kind names a built-in Kubernetes controller that
// auto-creates replacement pods when an existing replica disappears.
// Strategy A's pending-adoption Mark must apply to all of them so
// migration of e.g. a StatefulSet member doesn't trigger a
// replacement before the adoption pod takes over.
func isManagedPodControllerKind(kind string) bool {
	switch kind {
	case "ReplicaSet", "StatefulSet", "DaemonSet", "Job":
		return true
	}
	return false
}
