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
// persist: cross-boundary invariants are (1) never panics, including with
// a directory named persist.json and a regular file where a sandbox dir
// is expected; (2) bytes that fail json.Unmarshal into SandboxPersist
// are never returned; (3) bytes that decode are returned with
// HypervisorType, HypervisorConfig, KataAgentConfig and
// HypervisorState byte-identical (modulo JSON compaction) to the decoded
// fields, and Path naming the file they were read from. The re-emission
// via MarshalVMConfig is checked the same way, except that an empty
// HypervisorConfig is the documented error case (no blob served).
func FuzzFindSandboxPersist(f *testing.F) {
	seeds := []string{
		`{"HypervisorState":{"Pid":7},"Config":{"HypervisorType":"qemu","HypervisorConfig":{"path":"/opt/kata/bin/qemu-a"},"KataAgentConfig":{"debug":true}}}`,
		`{"HypervisorState":{"Pid":42},"Config":{"HypervisorType":"qemu","HypervisorConfig":{"path":"/opt/kata/bin/qemu"},"KataAgentConfig":{"debug":true}}}`,
		`{}`,
		`{"Config":{"HypervisorType":"qemu","HypervisorConfig":null,"KataAgentConfig":null}}`,
		`null`,
		`[]`,
		`{"Config":{"HypervisorType":123}}`,
		`{"HypervisorState":"x","Config":{"HypervisorConfig":"notjson"}}`,
		`{"Config":{"HypervisorConfig":"notjson"}}`,
		`{"HypervisorState":{"Pid":"7"}}`,
		`{"Config":null}`,
		`{"Config":{"HypervisorType":"qemu","HypervisorConfig":{"nested":{"deep":[1,2,3]}}}}`,
		"not json",
		"{",
		"",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		root := t.TempDir()
		sandboxDir := filepath.Join(root, "sb-1")
		if err := os.MkdirAll(sandboxDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Sibling entries that must be skipped without a panic: a
		// directory where a persist.json file is expected, plus a
		// regular file where a sandbox directory is expected.
		// "sb-1" sorts before "sb-decoy" ('1' < 'd'), so the seeded
		// file is scanned first.
		if err := os.MkdirAll(filepath.Join(root, "sb-decoy", "persist.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "sb-file"), []byte("not a dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		persistPath := filepath.Join(sandboxDir, "persist.json")
		if err := os.WriteFile(persistPath, data, 0o600); err != nil {
			t.Fatal(err)
		}

		got := FindSandboxPersist(root) // must not panic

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
		if got.Path != persistPath {
			t.Fatalf("Path = %q, want %q", got.Path, persistPath)
		}
		if got.Config.HypervisorType != want.Config.HypervisorType {
			t.Fatalf("HypervisorType = %q, want %q", got.Config.HypervisorType, want.Config.HypervisorType)
		}
		if !jsonEqualBytes(t, got.HypervisorState, want.HypervisorState) ||
			!jsonEqualBytes(t, got.Config.HypervisorConfig, want.Config.HypervisorConfig) ||
			!jsonEqualBytes(t, got.Config.KataAgentConfig, want.Config.KataAgentConfig) {
			t.Fatalf("raw blobs altered by scanner:\nwant hs=%s hc=%s ac=%s\ngot  hs=%s hc=%s ac=%s",
				want.HypervisorState, want.Config.HypervisorConfig, want.Config.KataAgentConfig,
				got.HypervisorState, got.Config.HypervisorConfig, got.Config.KataAgentConfig)
		}

		// Round-trip: the served pieces must re-marshal into a VMConfig
		// whose raw blobs are the decoded ones verbatim (the factory
		// loader consumes MarshalVMConfig output by these field names).
		// An empty HypervisorConfig is an error with no blob, never a
		// null-carrying blob a caller could serve as usable; a decoded
		// persist can carry it absent. Any other error is unexpected,
		// and no blob may be served on error either.
		vm, err := MarshalVMConfig(got.Config.HypervisorType, got.Config.HypervisorConfig, got.Config.KataAgentConfig)
		if len(want.Config.HypervisorConfig) == 0 {
			if err == nil {
				t.Fatalf("MarshalVMConfig with empty HypervisorConfig = %s, want error", vm)
			}
			if vm != nil {
				t.Fatalf("MarshalVMConfig with empty HypervisorConfig blob = %s, want nil on error", vm)
			}
			return
		}
		if err != nil {
			t.Fatalf("MarshalVMConfig to error on decoded persist: %v (blob %s, %+v)", err, vm, want)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(vm, &m); err != nil {
			t.Fatalf("MarshalVMConfig output does not decode: %v (%s)", err, vm)
		}
		if len(m) != 3 {
			t.Fatalf("MarshalVMConfig keys = %v, want exactly 3", m)
		}
		var ht string
		if err := json.Unmarshal(m["HypervisorType"], &ht); err != nil || ht != want.Config.HypervisorType {
			t.Fatalf("re-emitted HypervisorType = %q (err %v), want %q", ht, err, want.Config.HypervisorType)
		}
		if !jsonEqualBytes(t, m["HypervisorConfig"], want.Config.HypervisorConfig) ||
			!jsonEqualBytes(t, m["AgentConfig"], want.Config.KataAgentConfig) {
			t.Fatalf("re-emitted blobs altered:\nwant hc=%s ac=%s\ngot  hc=%s ac=%s",
				want.Config.HypervisorConfig, want.Config.KataAgentConfig,
				m["HypervisorConfig"], m["AgentConfig"])
		}
	})
}

// jsonEqualBytes compares two JSON values semantically (compacted), so
// whitespace differences from re-marshalling do not count as alteration
// but any value change does. RawMessage nil and "null" both mean absent.
func jsonEqualBytes(t *testing.T, a, b []byte) bool {
	t.Helper()
	compact := func(v []byte) string {
		if len(v) == 0 {
			return "null"
		}
		var buf bytes.Buffer
		if err := json.Compact(&buf, v); err != nil {
			t.Fatalf("compact %q: %v", v, err)
		}
		return buf.String()
	}
	return compact(a) == compact(b)
}
