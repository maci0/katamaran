package orchestrator

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// A server that returns the same continue token on every page would make
// each paginated List refetch the same page forever. The guard must fail
// the List instead of spinning.
func TestListKataPods_StuckContinueTokenFails(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("list", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.PodList{ListMeta: metav1.ListMeta{Continue: "stuck"}}, nil
	})
	_, err := (&nativeDiscoverer{client: cs}).ListKataPods(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no progress") {
		t.Fatalf("ListKataPods err = %v, want no-progress error", err)
	}
}

func TestListKataNodes_StuckContinueTokenFails(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("list", "nodes", func(a clienttesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.NodeList{ListMeta: metav1.ListMeta{Continue: "stuck"}}, nil
	})
	_, err := (&nativeDiscoverer{client: cs}).ListKataNodes(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no progress") {
		t.Fatalf("ListKataNodes err = %v, want no-progress error", err)
	}
}

func TestInflight_StuckContinueTokenFails(t *testing.T) {
	t.Parallel()
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("list", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		return true, &batchv1.JobList{ListMeta: metav1.ListMeta{Continue: "stuck"}}, nil
	})
	n := &native{client: cs, namespace: "default"}
	_, _, err := n.inflightForSourcePod(context.Background(), Request{SourcePod: &PodRef{Name: "pod", Namespace: "ns"}})
	if err == nil || !strings.Contains(err.Error(), "no progress") {
		t.Fatalf("inflightForSourcePod err = %v, want no-progress error", err)
	}
}
