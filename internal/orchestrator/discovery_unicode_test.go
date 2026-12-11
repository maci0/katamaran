package orchestrator

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// A node registered under its NFC name must be findable by the NFD
// spelling of the same name (macOS client, manual entry): SameNode
// already compares node names under NFC, so the lookup that feeds it
// must not use raw byte equality against the apiserver.
func TestNativeDiscoverer_LookupNodeInternalIPNFD(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "caf\u00e9-node"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: "10.0.1.7"},
		}},
	})
	d := &nativeDiscoverer{client: cs}
	ip, err := d.LookupNodeInternalIP(context.Background(), "cafe\u0301-node")
	if err != nil {
		if errors.Is(err, ErrNodeNotFound) {
			t.Fatalf("NFD node lookup missed NFC node: %v", err)
		}
		t.Fatal(err)
	}
	if ip != "10.0.1.7" {
		t.Fatalf("LookupNodeInternalIP(NFD) = %q, want 10.0.1.7", ip)
	}
	// A genuinely different node still misses.
	if _, err := d.LookupNodeInternalIP(context.Background(), "cafe-node"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("LookupNodeInternalIP(cafe-node) err = %v, want ErrNodeNotFound", err)
	}
}

// Same policy for pod identity lookups: the NFD spelling of a pod name
// must resolve to the NFC-registered pod.
func TestNativeDiscoverer_LookupPodNodeNFD(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "caf\u00e9-vm"},
		Spec:       corev1.PodSpec{NodeName: "n1"},
	})
	d := &nativeDiscoverer{client: cs}
	node, err := d.LookupPodNode(context.Background(), "default", "cafe\u0301-vm")
	if err != nil {
		t.Fatal(err)
	}
	if node != "n1" {
		t.Fatalf("LookupPodNode(NFD) = %q, want n1", node)
	}
}
