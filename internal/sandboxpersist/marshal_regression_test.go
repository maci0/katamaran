package sandboxpersist

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestMarshalVMConfigRejectsUnusableConfig pins that an empty or invalid
// hypervisor config is an error with no blob, never a null-carrying blob a
// caller could serve as a usable VMConfig.
func TestMarshalVMConfigRejectsUnusableConfig(t *testing.T) {
	t.Parallel()
	for name, hypCfg := range map[string]json.RawMessage{
		"empty":   nil,
		"invalid": json.RawMessage(`{invalid`),
	} {
		got, err := MarshalVMConfig("qemu", hypCfg, json.RawMessage(`{"debug":true}`))
		if err == nil {
			t.Fatalf("%s: MarshalVMConfig err = nil (blob %s), want error", name, got)
		}
		if got != nil {
			t.Fatalf("%s: MarshalVMConfig blob = %s, want nil on error", name, got)
		}
	}
}

// TestFindSandboxPersist_SkipsOversizedPersist pins the size bound: an
// oversized persist.json is skipped (with a warning) instead of being read
// whole into memory on every factory poll.
func TestFindSandboxPersist_SkipsOversizedPersist(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "sb-huge")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir sandbox: %v", err)
	}
	huge := bytes.Repeat([]byte("x"), MaxPersistBytes+1)
	if err := os.WriteFile(filepath.Join(dir, "persist.json"), huge, 0o600); err != nil {
		t.Fatalf("write persist.json: %v", err)
	}
	if got := FindSandboxPersist(root); got != nil {
		t.Fatalf("FindSandboxPersist = %+v, want nil for oversized persist.json", got)
	}
}
