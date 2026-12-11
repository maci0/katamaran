package sandboxpersist

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeSandboxPersist seeds root-rooted sandbox dirs the way Kata stages
// them: <root>/<uuid>/persist.json with HypervisorState.Pid and a Config
// block. tag distinguishes sandboxes inside HypervisorConfig.
func writeSandboxPersist(t *testing.T, root, uuid string, pid int, tag string) {
	t.Helper()

	dir := filepath.Join(root, uuid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir sandbox %s: %v", uuid, err)
	}
	persist := fmt.Sprintf(
		`{"HypervisorState":{"Pid":%d},"Config":{"HypervisorType":"qemu","HypervisorConfig":{"path":"/opt/kata/bin/qemu-%s"},"KataAgentConfig":{"debug":true}}}`,
		pid, tag,
	)
	if err := os.WriteFile(filepath.Join(dir, "persist.json"), []byte(persist), 0o600); err != nil {
		t.Fatalf("write persist.json: %v", err)
	}
}

// TestMarshalVMConfig pins the JSON contract consumed by the factory's node
// VMConfig loader (internal/factory tryLoadFromSandbox): three keys, raw
// passthrough of both config blobs, typed hypervisor field.
func TestMarshalVMConfig(t *testing.T) {
	t.Parallel()
	hypCfg := json.RawMessage(`{"path":"/opt/kata/bin/qemu-system-x86_64"}`)
	agentCfg := json.RawMessage(`{"debug":true}`)

	got, err := MarshalVMConfig("qemu", hypCfg, agentCfg)
	if err != nil {
		t.Fatalf("MarshalVMConfig: %v", err)
	}

	var m map[string]json.RawMessage
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("unmarshal MarshalVMConfig output %s: %v", got, err)
	}
	if len(m) != 3 {
		t.Fatalf("MarshalVMConfig keys = %v, want exactly 3 (factory reads these names)", m)
	}
	if string(m["HypervisorType"]) != `"qemu"` {
		t.Fatalf("HypervisorType = %s, want %q", m["HypervisorType"], "qemu")
	}
	if compactJSONBytes(t, m["HypervisorConfig"]) != compactJSONBytes(t, hypCfg) {
		t.Fatalf("HypervisorConfig = %s, want passthrough of %s", m["HypervisorConfig"], hypCfg)
	}
	if compactJSONBytes(t, m["AgentConfig"]) != compactJSONBytes(t, agentCfg) {
		t.Fatalf("AgentConfig = %s, want passthrough of %s", m["AgentConfig"], agentCfg)
	}
}

func compactJSONBytes(t *testing.T, data []byte) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, data); err != nil {
		t.Fatalf("compact JSON %s: %v", data, err)
	}
	return buf.String()
}

// TestFindSandboxPersist covers the sandbox persist.json scanner shared by
// the dest-side migration-meta enrichment and the factory's node VMConfig
// loader.
func TestFindSandboxPersist_PicksFirstReadableSandbox(t *testing.T) {
	root := t.TempDir()

	if err := os.MkdirAll(filepath.Join(root, "sb-empty"), 0o755); err != nil {
		t.Fatalf("mkdir empty sandbox: %v", err)
	}
	writeSandboxPersist(t, root, "sb-full", 7, "full")

	got := FindSandboxPersist(root)
	if got == nil {
		t.Fatal("FindSandboxPersist returned nil for a readable persist.json")
	}
	if want := filepath.Join(root, "sb-full", "persist.json"); got.Path != want {
		t.Fatalf("path = %q, want %q", got.Path, want)
	}
	if !strings.Contains(string(got.HypervisorState), `"Pid":7`) {
		t.Fatalf("HypervisorState = %s, want persist.json HypervisorState passthrough", got.HypervisorState)
	}
	if !strings.Contains(string(got.Config.HypervisorConfig), `qemu-full`) {
		t.Fatalf("HypervisorConfig = %s, want the seeded payload", got.Config.HypervisorConfig)
	}
}

func TestFindSandboxPersist_MissingRootReturnsNil(t *testing.T) {
	if got := FindSandboxPersist(filepath.Join(t.TempDir(), "no-such-root")); got != nil {
		t.Fatalf("FindSandboxPersist = %+v, want nil for missing root", got)
	}
}
