package orchestrator

import (
	"context"
	"fmt"

	"golang.org/x/text/unicode/norm"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// nativeDiscoverer is the only Discoverer implementation. Constructors
// return the Discoverer interface to keep the concrete type private.
type nativeDiscoverer struct {
	client kubernetes.Interface
}

// NewDiscoverer constructs a Discoverer using in-cluster service-account
// credentials when running in a pod, falling back to a kubeconfig (the given
// path, or the default loading rules when empty) for local development.
func NewDiscoverer(kubeconfig string) (Discoverer, error) {
	cfg, err := LoadRESTConfig(kubeconfig)
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("clientset: %w", err)
	}
	return &nativeDiscoverer{client: cs}, nil
}

// kataPodFieldSelector is the server-side filter for ListKataPods.
// spec.runtimeClassName is a selectable pod field, so the apiserver drops
// every non-kata pod before serialization: the picker otherwise transfers and
// decodes the whole cluster's pod list to keep a handful of VMs. The
// client-side check below stays as a backstop for an apiserver that ignores
// the selector.
const kataPodFieldSelector = "spec.runtimeClassName=" + KataRuntimeClassName

// discoverPageSize bounds each apiserver List page. The dashboard picker
// selects among a handful of kata pods/nodes, but an unpaginated List
// transfers the whole filtered collection in one response — large clusters
// pay a single unbounded marshal/decode. Paging with Continue keeps peak
// response size bounded; the fake clientset ignores Limit/Continue, so
// tests still see the full set in one page.
const discoverPageSize int64 = 500

// advanceContinueToken records a List page's continue token in seen and
// returns it for the next page. An empty token ends pagination. A token
// already seen means the server returned a page already fetched (a broken
// or replaying apiserver/proxy), so the loop would refetch the same page
// forever; fail instead of spinning. The caller keeps seen for the whole
// paginated List.
func advanceContinueToken(seen map[string]struct{}, returned string) (string, error) {
	if returned == "" {
		return "", nil
	}
	if _, dup := seen[returned]; dup {
		return "", fmt.Errorf("list pagination made no progress: continue token %q repeated", returned)
	}
	seen[returned] = struct{}{}
	return returned, nil
}

func (d *nativeDiscoverer) ListKataPods(ctx context.Context) ([]PodInfo, error) {
	// Serve from the apiserver watch cache: a quorum read would hit etcd for
	// every kata pod in the cluster each time the dashboard's pod picker
	// opens. The list feeds a user-facing dropdown, so watch-cache staleness
	// of a moment is irrelevant. Same rationale as native.poll's cacheRead.
	out := make([]PodInfo, 0)
	opts := metav1.ListOptions{
		FieldSelector:   kataPodFieldSelector,
		ResourceVersion: "0",
		Limit:           discoverPageSize,
	}
	seenContinue := map[string]struct{}{}
	for {
		list, err := d.client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("list pods: %w", err)
		}
		for _, p := range list.Items {
			if p.Spec.RuntimeClassName == nil || *p.Spec.RuntimeClassName != KataRuntimeClassName {
				continue
			}
			out = append(out, PodInfo{
				Namespace: p.Namespace,
				Name:      p.Name,
				Node:      p.Spec.NodeName,
				PodIP:     p.Status.PodIP,
			})
		}
		next, err := advanceContinueToken(seenContinue, list.GetContinue())
		if err != nil {
			return nil, fmt.Errorf("list pods: %w", err)
		}
		opts.Continue = next
		if opts.Continue == "" {
			break
		}
		// A paginated watch-cache list must pin the resource version:
		// the apiserver rejects Continue with RV="" and watch-cache
		// pages must all come from the same snapshot. The first page's
		// RV is that snapshot.
		if opts.ResourceVersion == "0" {
			opts.ResourceVersion = list.GetResourceVersion()
		}
	}
	return out, nil
}

func (d *nativeDiscoverer) ListKataNodes(ctx context.Context) ([]NodeInfo, error) {
	// Watch-cache read, same rationale as ListKataPods: node membership
	// changes on operator timescales, so a moment of staleness is free.
	out := make([]NodeInfo, 0)
	opts := metav1.ListOptions{
		LabelSelector:   KataNodeLabel,
		ResourceVersion: "0",
		Limit:           discoverPageSize,
	}
	seenContinue := map[string]struct{}{}
	for {
		list, err := d.client.CoreV1().Nodes().List(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("list nodes: %w", err)
		}
		for _, n := range list.Items {
			out = append(out, NodeInfo{
				Name:       n.Name,
				InternalIP: pickInternalIP(n.Status.Addresses),
			})
		}
		next, err := advanceContinueToken(seenContinue, list.GetContinue())
		if err != nil {
			return nil, fmt.Errorf("list nodes: %w", err)
		}
		opts.Continue = next
		if opts.Continue == "" {
			break
		}
		if opts.ResourceVersion == "0" {
			opts.ResourceVersion = list.GetResourceVersion()
		}
	}
	return out, nil
}

// NodeExists answers the readiness boolean with one bounded page: the
// apiserver serializes at most one node object instead of the full
// kata-node list ListKataNodes would page through and project.
func (d *nativeDiscoverer) NodeExists(ctx context.Context) (bool, error) {
	list, err := d.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector:   KataNodeLabel,
		ResourceVersion: "0",
		Limit:           1,
	})
	if err != nil {
		return false, fmt.Errorf("list nodes: %w", err)
	}
	return len(list.Items) > 0, nil
}

// nfc is the one normalization applied to apiserver object keys: node
// and pod names are registered NFC, while callers may supply the NFD
// spelling (macOS client, manual entry). SameNode already compares
// node names under NFC, so a raw-byte Get here would miss the object
// SameNode then treats as equal. ASCII keys are unaffected.
func nfc(s string) string { return norm.NFC.String(s) }

func (d *nativeDiscoverer) LookupPodNode(ctx context.Context, namespace, name string) (string, error) {
	info, err := d.LookupSourcePod(ctx, namespace, name)
	if err != nil {
		return "", err
	}
	if info.Node == "" {
		return "", fmt.Errorf("pod %s/%s has no nodeName", nfc(namespace), nfc(name))
	}
	return info.Node, nil
}

func (d *nativeDiscoverer) LookupNodeInternalIP(ctx context.Context, name string) (string, error) {
	name = nfc(name)
	n, err := d.client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("get node %s: %w: %w", name, ErrNodeNotFound, err)
		}
		return "", fmt.Errorf("get node %s: %w", name, err)
	}
	ip := pickInternalIP(n.Status.Addresses)
	if ip == "" {
		return "", fmt.Errorf("node %s has no InternalIP", name)
	}
	return ip, nil
}

// LookupSourcePod reads the pod once and returns both the node and the
// scheduling constraints, so the auto-select dispatch path does not issue two
// sequential Gets for the same object.
func (d *nativeDiscoverer) LookupSourcePod(ctx context.Context, namespace, name string) (SourcePodInfo, error) {
	namespace, name = nfc(namespace), nfc(name)
	p, err := d.client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return SourcePodInfo{}, fmt.Errorf("get pod %s/%s: %w: %w", namespace, name, ErrPodNotFound, err)
		}
		return SourcePodInfo{}, fmt.Errorf("get pod %s/%s: %w", namespace, name, err)
	}
	return SourcePodInfo{
		Node: p.Spec.NodeName,
		UID:  string(p.UID),
		PodScheduling: PodScheduling{
			NodeSelector: p.Spec.NodeSelector,
			Tolerations:  p.Spec.Tolerations,
		},
	}, nil
}

// podForCleanup resolves ref to the pod cleanup may act on. A UID-pinned
// ref (captured at dispatch) whose current pod carries a different UID
// means the original pod is already gone and a replacement reused the
// name: replayed cleanup must be a no-op, not delete the replacement.
// A missing pod is likewise already the desired state. Both report
// ok=false with a nil error; every other lookup failure propagates.
func (d *nativeDiscoverer) podForCleanup(ctx context.Context, ref PodRef) (namespace, name string, ok bool, err error) {
	namespace, name = norm.NFC.String(ref.Namespace), norm.NFC.String(ref.Name)
	if ref.UID == "" {
		return namespace, name, true, nil
	}
	p, gerr := d.client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if gerr != nil {
		if apierrors.IsNotFound(gerr) {
			return "", "", false, nil
		}
		return "", "", false, gerr
	}
	if string(p.UID) != ref.UID {
		return "", "", false, nil
	}
	return namespace, name, true, nil
}

func (d *nativeDiscoverer) DeletePod(ctx context.Context, ref PodRef) error {
	namespace, name, ok, err := d.podForCleanup(ctx, ref)
	if err != nil || !ok {
		return err
	}
	if err := d.client.CoreV1().Pods(namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (d *nativeDiscoverer) OrphanAndDeletePod(ctx context.Context, ref PodRef) error {
	namespace, name, ok, err := d.podForCleanup(ctx, ref)
	if err != nil || !ok {
		return err
	}
	// Remove ownerReferences so the parent controller won't reschedule
	patch := []byte(`{"metadata":{"ownerReferences":null}}`)
	if _, err := d.client.CoreV1().Pods(namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("orphan pod %s/%s: %w", namespace, name, err)
	}
	if err := d.client.CoreV1().Pods(namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete orphaned pod %s/%s: %w", namespace, name, err)
	}
	return nil
}

func pickInternalIP(addrs []corev1.NodeAddress) string {
	for _, a := range addrs {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}
