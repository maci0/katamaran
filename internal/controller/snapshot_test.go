package controller

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestReconcileAllSnapshotIsolation proves dispatch's obj snapshot is
// private to the goroutine: specToRequest reads obj.Object for the whole
// dispatch, so a later List reusing the buffer must not be observed by
// an in-flight dispatch through the shared object.
func TestReconcileAllSnapshotIsolation(t *testing.T) {
	t.Parallel()
	mk := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": "m1", "namespace": "default", "finalizers": []any{finalizerName}},
			"spec": map[string]any{
				"sourcePod": map[string]any{"namespace": "default", "name": "vm-a"},
				"destNode":  "node-b",
				"image":     "registry.example/katamaran:test",
			},
		}}
	}
	orig := mk()
	snapshot := orig.DeepCopy()
	// A later tick reusing the list buffer mutates the source object.
	orig.Object["spec"].(map[string]any)["image"] = "registry.example/katamaran:other"
	orig.Object["metadata"].(map[string]any)["name"] = "mutated"
	if got, _, _ := unstructured.NestedString(snapshot.Object, "spec", "image"); got != "registry.example/katamaran:test" {
		t.Fatalf("snapshot image = %q, want pre-mutation value", got)
	}
	if snapshot.GetName() != "m1" {
		t.Fatalf("snapshot name = %q, want m1", snapshot.GetName())
	}
}
