package sandboxpersist

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// FuzzFindSandboxPersist drives arbitrary persist.json bytes through the
// scanner both readers share (dest migration-meta enrichment and the
// factory's VMConfig loader). The file is Kata-written node-local state,
// but a corrupt or foreign sandbox dir must never be served as a valid
// persist: cross-boundary invariants are (1) never panics; (2) bytes that
// fail json.Unmarshal into SandboxPersist are never returned; (3) bytes
// that decode are returned with HypervisorType, HypervisorConfig,
// KataAgentConfig and HypervisorState byte-identical to the decoded
// fields, and Path naming the file they were read from.
func FuzzFindSandboxPersist(f *testing.F) {
	seeds := []string{
		`{"HypervisorState":{"Pid":7},"Config":{"HypervisorType":"qemu","HypervisorConfig":{"path":"/opt/kata/bin/qemu-a"},"KataAgentConfig":{"debug":true}}}`,
		`{}`,
		`null`,
		`[]`,
		`{"Config":{"HypervisorType":123}}`,
		`{"HypervisorState":"x","Config":{"HypervisorConfig":"notjson"}}`,
		`{"HypervisorState":{"Pid":"7"}}`,
		`{"Config":null}`,
		"not json",
		"",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		root := t.TempDir()
		dir := filepath.Join(root, "sandbox-1")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		wantPath := filepath.Join(dir, "persist.json")
		if err := os.WriteFile(wantPath, data, 0o600); err != nil {
			t.Fatal(err)
		}

		got := FindSandboxPersist(root)

		var want SandboxPersist
		if err := json.Unmarshal(data, &want); err != nil {
			if got != nil {
				t.Fatalf("undecodable persist.json served: %+v", got)
			}
			return
		}
		if got == nil {
			t.Fatalf("decoded persist.json not served (want %+v)", want)
		}
		if got.Path != wantPath {
			t.Fatalf("Path = %q, want %q", got.Path, wantPath)
		}
		if got.Config.HypervisorType != want.Config.HypervisorType ||
			!bytes.Equal(got.Config.HypervisorConfig, want.Config.HypervisorConfig) ||
			!bytes.Equal(got.Config.KataAgentConfig, want.Config.KataAgentConfig) ||
			!bytes.Equal(got.HypervisorState, want.HypervisorState) {
			t.Fatalf("served persist mismatch\nwant %+v\ngot  %+v", want, *got)
		}
		// Round-trip: the served pieces must re-marshal into a VMConfig
		// whose raw blobs are the decoded ones verbatim (the factory
		// loader consumes MarshalVMConfig output by these field names).
		vm := MarshalVMConfig(got.Config.HypervisorType, got.Config.HypervisorConfig, got.Config.KataAgentConfig)
		var m map[string]json.RawMessage
		if err := json.Unmarshal(vm, &m); err != nil {
			t.Fatalf("MarshalVMConfig output does not decode: %v (%s)", err, vm)
		}
		// An empty RawMessage marshals as null, so normalize before comparing.
		rawOrNull := func(b []byte) []byte {
			if len(b) == 0 {
				return []byte("null")
			}
			return b
		}
		if !bytes.Equal(m["HypervisorConfig"], rawOrNull(want.Config.HypervisorConfig)) ||
			!bytes.Equal(m["AgentConfig"], rawOrNull(want.Config.KataAgentConfig)) {
			t.Fatalf("MarshalVMConfig blobs mismatch: want hyp=%s agent=%s got map %v",
				want.Config.HypervisorConfig, want.Config.KataAgentConfig, m)
		}
	})
}
