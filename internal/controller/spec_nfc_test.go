package controller

import "testing"

// An NFD-spelled spec.sourcePod.namespace (macOS/UTF-8 client) must
// satisfy the CR-namespace pin against the apiserver NFC namespace and
// be stored NFC downstream, instead of being rejected as a
// cross-namespace reference. The destPod pin follows the same policy.
func TestSpecToRequest_NFDSameNamespace(t *testing.T) {
	t.Parallel()
	obj := map[string]any{
		"spec": map[string]any{
			"sourcePod": map[string]any{"namespace": "cafe\u0301", "name": "vm-a"},
			"destPod":   map[string]any{"namespace": "cafe\u0301", "name": "vm-b"},
			"destNode":  "worker-b",
			"image":     "katamaran:dev",
		},
	}
	req, err := specToRequest(obj, "caf\u00e9")
	if err != nil {
		t.Fatalf("specToRequest(NFD twins) = %v, want no error", err)
	}
	if req.SourcePod == nil || req.SourcePod.Namespace != "caf\u00e9" {
		t.Fatalf("SourcePod = %+v, want NFC caf\u00e9/vm-a", req.SourcePod)
	}
	if req.DestPod == nil || req.DestPod.Namespace != "caf\u00e9" {
		t.Fatalf("DestPod = %+v, want NFC caf\u00e9/vm-b", req.DestPod)
	}
	// A genuinely different namespace still fails closed.
	obj2 := map[string]any{
		"spec": map[string]any{
			"sourcePod": map[string]any{"namespace": "other", "name": "vm-a"},
			"image":     "katamaran:dev",
		},
	}
	if _, err := specToRequest(obj2, "caf\u00e9"); err == nil {
		t.Fatal("cross-namespace spec must still be rejected")
	}
}
