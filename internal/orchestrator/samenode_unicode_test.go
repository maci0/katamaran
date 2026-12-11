package orchestrator

import "testing"

func TestSameNodeNFC(t *testing.T) {
	t.Parallel()
	if !SameNode("caf\u00e9-node", "cafe\u0301-node") || !SameNode("worker-a", "worker-a") {
		t.Fatal("NFC/NFD spellings of same node must match")
	}
	if SameNode("worker-a", "worker-b") || SameNode("caf\u00e9-node", "cafe-node") {
		t.Fatal("distinct nodes must not match")
	}
}
