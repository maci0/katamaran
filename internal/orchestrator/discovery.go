package orchestrator

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
)

// ErrPodNotFound and ErrNodeNotFound mark discoverer lookups for objects
// that do not exist, so HTTP callers can answer 404 instead of a generic
// 400. The native discoverer wraps the apiserver NotFound error, which
// HTTP layers also match directly via apierrors.IsNotFound.
var (
	ErrPodNotFound  = errors.New("pod not found")
	ErrNodeNotFound = errors.New("node not found")
)

// PodScheduling carries the scheduling constraints copied from a source pod
// so that the destination Job can inherit them when destNode is omitted
// (automatic destination node selection).
type PodScheduling struct {
	NodeSelector map[string]string
	Tolerations  []corev1.Toleration
}

// SourcePodInfo is everything the migration dispatch path needs from the
// source pod, in one apiserver read: the node it runs on plus the scheduling
// constraints a destination Job inherits when destNode is omitted.
type SourcePodInfo struct {
	// Node is spec.nodeName, empty while the pod is still Pending.
	Node string
	// UID is metadata.uid of the pod as observed at dispatch. The
	// controller persists it on the Migration CR so post-success
	// source cleanup can target exactly this pod incarnation on
	// replay, instead of whatever pod later reuses the name.
	UID string
	PodScheduling
}

// PodInfo is the projection of a Kubernetes pod that the orchestrator and
// dashboard care about: identity, scheduling node, and pod IP.
type PodInfo struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Node      string `json:"node"`
	PodIP     string `json:"pod_ip"`
}

// NodeInfo is the projection of a Kubernetes node: name + InternalIP.
type NodeInfo struct {
	Name       string `json:"name"`
	InternalIP string `json:"internal_ip"`
}

// Discoverer enumerates kata-qemu pods and kata-runtime nodes from a
// Kubernetes cluster. It backs the dashboard's pod-picker dropdowns and
// the Migration CRD controller's source-pod / dest-node resolution.
//
// The only implementation lives in discovery_native.go and uses client-go
// directly against the apiserver (in-cluster service-account credentials,
// or a kubeconfig fallback for local development). Construct via
// NewDiscoverer.
type Discoverer interface {
	// ListKataPods returns all pods in the cluster whose runtimeClassName is
	// kata-qemu (across all namespaces).
	ListKataPods(ctx context.Context) ([]PodInfo, error)

	// ListKataNodes returns all nodes labeled katacontainers.io/kata-runtime=true.
	ListKataNodes(ctx context.Context) ([]NodeInfo, error)

	// LookupPodNode returns spec.nodeName for the named pod. Returns an error
	// if the pod has no nodeName (e.g. still Pending).
	LookupPodNode(ctx context.Context, namespace, name string) (string, error)

	// LookupNodeInternalIP returns the InternalIP address for the named node.
	LookupNodeInternalIP(ctx context.Context, name string) (string, error)

	// NodeExists reports whether at least one kata-runtime node exists,
	// via a single bounded list page. Readiness probes call it on a
	// timer; a full ListKataNodes would transfer every node's addresses
	// to answer one boolean.
	NodeExists(ctx context.Context) (bool, error)

	// LookupSourcePod returns the named pod's node and scheduling constraints
	// together. Callers that need both should prefer this over calling
	// LookupPodNode and LookupPodScheduling in sequence, which reads the same
	// object twice.
	LookupSourcePod(ctx context.Context, namespace, name string) (SourcePodInfo, error)

	// DeletePod deletes the named pod. Idempotent: a missing pod is
	// already the desired state, so nil is returned. When ref.UID is
	// set, only the pod incarnation with that UID is deleted; a
	// replacement pod reusing the name is left alone, so a replayed
	// cleanup converges instead of destroying the replacement.
	DeletePod(ctx context.Context, ref PodRef) error

	// OrphanAndDeletePod removes the pod's ownerReferences (so the parent
	// controller won't reschedule) and then deletes it. Idempotent on a
	// missing pod, with the same UID pinning as DeletePod.
	OrphanAndDeletePod(ctx context.Context, ref PodRef) error
}

// KataRuntimeClassName is the kata runtime class used to filter discoverable
// pods. Aligns with what kata-deploy installs as the default.
const KataRuntimeClassName = "kata-qemu"

// KataNodeLabel is the label kata-deploy applies to nodes after a successful
// install. Used to filter nodes the migrator can target.
const KataNodeLabel = "katacontainers.io/kata-runtime=true"
