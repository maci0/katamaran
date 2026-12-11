package migration

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestEmitVMConfig_IncompletePersistEmitsNothing pins that a persist.json
// whose HypervisorState.Pid matches but whose HypervisorConfig is missing
// emits no markers (rather than a base64 blob carrying a null config that
// consumers would treat as present-but-broken adoption data).
func TestEmitVMConfig_IncompletePersistEmitsNothing(t *testing.T) {
	// Not parallel: swaps sandboxpersist.Root.
	root := t.TempDir()
	withKataSBSRoot(t, root)

	const qemuPID = 4242
	dir := filepath.Join(root, "sb-incomplete")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir sandbox: %v", err)
	}
	persist := []byte(`{"HypervisorState":{"Pid":4242},"Config":{"HypervisorType":"qemu","KataAgentConfig":{"debug":true}}}`)
	if err := os.WriteFile(filepath.Join(dir, "persist.json"), persist, 0o600); err != nil {
		t.Fatalf("write persist.json: %v", err)
	}

	var buf bytes.Buffer
	emitVMConfig(qemuPID, "", &buf)
	out := buf.String()
	for _, marker := range []string{"KATAMARAN_VMCONFIG_B64=", "KATAMARAN_AGENTCONFIG_B64="} {
		if got := markerLines(t, out, marker); len(got) != 0 {
			t.Fatalf("%s emitted for incomplete persist.json: %v", marker, got)
		}
	}
}
