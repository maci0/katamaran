package migrationmeta

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// FuzzMigrationMetaWriteRead drives arbitrary field values through the
// real writer (dest binary, privileged Job) -> published file -> reader
// (factory watcher) pair. The factory scan harness covers undecodable
// bytes arriving at the reader, but nothing fuzzes the writer side of
// this trust/persistence boundary: a meta the writer publishes must be
// exactly the meta the reader decodes, or the factory silently offers
// the wrong VM (or none) for adoption. Invariants: a publish either
// fails loudly with no file left behind, or succeeds and the file at the
// returned path re-decodes to the identical meta (RawMessage fields
// compared by decoded value, since MarshalIndent re-indents them); the
// only bytes ever left in the directory are the published meta file.
func FuzzMigrationMetaWriteRead(f *testing.F) {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	seeds := []MigrationMeta{
		{ID: "sandbox-1", QEMUPid: 4242, QMPSocket: "/run/vc/vm/sandbox-1/qmp.sock", VirtiofsdPid: 4243, HypervisorState: raw(`{"pid":4242}`), CPU: 8, Memory: 16384, VMConfig: raw(`{"HypervisorType":"qemu"}`), AgentConfig: raw(`{"Debug":true}`)},
		{},
		{ID: "../evil", QEMUPid: -1, VirtiofsdPid: -99},
		{ID: "x", HypervisorState: raw(`{`)},
		{ID: "x", VMConfig: raw(`"not-an-object"`)},
		{ID: "x", AgentConfig: raw(`null`)},
		{ID: "x", HypervisorState: raw(`[1,2,3]`), CPU: 4294967295, Memory: 4294967295},
		{ID: "n\u0301fd", QMPSocket: "/tmp/qmp.sock"},
	}
	for _, m := range seeds {
		f.Add(m.ID, m.QMPSocket, m.QEMUPid, m.VirtiofsdPid, string(m.HypervisorState), m.CPU, m.Memory, string(m.VMConfig), string(m.AgentConfig))
	}

	f.Fuzz(func(t *testing.T, id, qmpSocket string, qemuPid, virtiofsdPid int64, hypervisorState string, cpu, memory uint32, vmConfig, agentConfig string) {
		want := MigrationMeta{
			ID:              id,
			QEMUPid:         qemuPid,
			QMPSocket:       qmpSocket,
			VirtiofsdPid:    virtiofsdPid,
			HypervisorState: json.RawMessage(hypervisorState),
			CPU:             cpu,
			Memory:          memory,
			VMConfig:        json.RawMessage(vmConfig),
			AgentConfig:     json.RawMessage(agentConfig),
		}
		dir := t.TempDir()
		path, err := WriteMigrationMetaFile(dir, want)
		if err != nil {
			if path != "" {
				// The only error that may carry a path is the
				// post-publish flush/close failure, which still
				// published a complete file (documented on the
				// writer); any published bytes must decode to want.
				rawBytes, rerr := os.ReadFile(path)
				if rerr != nil {
					t.Fatalf("writer returned path %q with error %v but published bytes are unreadable: %v", path, err, rerr)
				}
				var got MigrationMeta
				if uerr := json.Unmarshal(rawBytes, &got); uerr != nil {
					t.Fatalf("writer published undecodable meta at %q (err %v): %v (%s)", path, err, uerr, rawBytes)
				}
				assertMetaEqual(t, want, got)
				return
			}
			entries, rerr := os.ReadDir(dir)
			if rerr != nil {
				t.Fatalf("read dir after failed publish: %v", rerr)
			}
			if len(entries) != 0 {
				t.Fatalf("failed publish (err %v) left %d entries in dir, want 0", err, len(entries))
			}
			return
		}
		if path != filepath.Join(dir, MigrationMetaFile) {
			t.Fatalf("path = %s, want %s", path, filepath.Join(dir, MigrationMetaFile))
		}
		rawBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read published metadata: %v", err)
		}
		var got MigrationMeta
		if err := json.Unmarshal(rawBytes, &got); err != nil {
			t.Fatalf("published metadata does not re-decode: %v (%s)", err, rawBytes)
		}
		assertMetaEqual(t, want, got)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir after publish: %v", err)
		}
		for _, e := range entries {
			if e.Name() != MigrationMetaFile {
				t.Fatalf("staging file %q left behind after publish", e.Name())
			}
		}
	})
}

func assertMetaEqual(t *testing.T, want, got MigrationMeta) {
	t.Helper()
	// encoding/json replaces invalid UTF-8 bytes in strings with U+FFFD,
	// so the oracle is want as stdlib JSON encodes it, not the raw input:
	// what the publish path must preserve is every field stdlib keeps.
	encoded, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal oracle meta: %v", err)
	}
	var norm MigrationMeta
	if err := json.Unmarshal(encoded, &norm); err != nil {
		t.Fatalf("decode oracle meta: %v", err)
	}
	want = norm
	if got.ID != want.ID || got.QEMUPid != want.QEMUPid || got.QMPSocket != want.QMPSocket ||
		got.VirtiofsdPid != want.VirtiofsdPid || got.CPU != want.CPU || got.Memory != want.Memory {
		t.Fatalf("round-trip mismatch\nwant %+v\ngot  %+v", want, got)
	}
	for name, pair := range map[string][2]json.RawMessage{
		"hypervisor_state": {got.HypervisorState, want.HypervisorState},
		"vm_config":        {got.VMConfig, want.VMConfig},
		"agent_config":     {got.AgentConfig, want.AgentConfig},
	} {
		if len(pair[0]) == 0 && len(pair[1]) == 0 {
			continue
		}
		var gv, wv any
		if err := json.Unmarshal(pair[1], &wv); err != nil {
			continue // writer must have rejected this publish; unreachable on the success path
		}
		if err := json.Unmarshal(pair[0], &gv); err != nil {
			t.Fatalf("%s published as undecodable %s: %v", name, pair[0], err)
		}
		// Compare canonical encodings so key order / whitespace from
		// MarshalIndent cannot mask a value change.
		wb, _ := json.Marshal(wv)
		gb, _ := json.Marshal(gv)
		if !bytes.Equal(wb, gb) {
			t.Fatalf("%s round-trip = %s, want %s", name, gb, wb)
		}
	}
}
