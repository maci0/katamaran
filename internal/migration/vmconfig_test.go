package migration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/migrationmeta"
	"github.com/maci0/katamaran/internal/qmp"
	"github.com/maci0/katamaran/internal/qmptest"
	"github.com/maci0/katamaran/internal/sandboxpersist"
	"github.com/maci0/katamaran/internal/testutil"
)

func markerLines(t *testing.T, out, marker string) []string {
	t.Helper()

	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, marker) {
			lines = append(lines, strings.TrimPrefix(line, marker))
		}
	}
	return lines
}

// writeSandboxPersist seeds sandboxpersist.Root-rooted sandbox dirs the way Kata
// stages them: <root>/<uuid>/persist.json with HypervisorState.Pid and a
// Config block. tag distinguishes sandboxes inside HypervisorConfig.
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

// withKataSBSRoot points sandboxpersist.Root at dir for the duration of the test.
// Callers must not be parallel (package-level seam).
func withKataSBSRoot(t *testing.T, dir string) {
	t.Helper()
	prev := sandboxpersist.Root
	sandboxpersist.Root = dir
	t.Cleanup(func() { sandboxpersist.Root = prev })
}

func compactJSONBytes(t *testing.T, data []byte) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, data); err != nil {
		t.Fatalf("compact JSON %s: %v", data, err)
	}
	return buf.String()
}

// TestEmitVMConfig_MatchingPidEmitsMarkers locks the source side of the
// adoption pipeline: emitVMConfig must find the persist.json whose
// HypervisorState.Pid matches the live QEMU pid (skipping other sandboxes)
// and print exactly one KATAMARAN_VMCONFIG_B64 plus one
// KATAMARAN_AGENTCONFIG_B64 line carrying base64 payloads that decode to
// the shapes the dest binary and factory consume. A wrong or missing
// marker here silently degrades every migration to a cold-start VM.
func TestEmitVMConfig_MatchingPidEmitsMarkers(t *testing.T) {
	// Not parallel: swaps sandboxpersist.Root.
	root := t.TempDir()
	withKataSBSRoot(t, root)

	const qemuPID = 4242
	writeSandboxPersist(t, root, "sb-other", 9999, "other")
	writeSandboxPersist(t, root, "sb-mine", qemuPID, "mine")

	var buf bytes.Buffer
	emitVMConfig(qemuPID, "", &buf)
	out := buf.String()

	vmPayloads := markerLines(t, out, "KATAMARAN_VMCONFIG_B64=")
	if len(vmPayloads) != 1 {
		t.Fatalf("emitted %d KATAMARAN_VMCONFIG_B64 markers, want exactly 1; stdout:\n%s", len(vmPayloads), out)
	}
	agentPayloads := markerLines(t, out, "KATAMARAN_AGENTCONFIG_B64=")
	if len(agentPayloads) != 1 {
		t.Fatalf("emitted %d KATAMARAN_AGENTCONFIG_B64 markers, want exactly 1; stdout:\n%s", len(agentPayloads), out)
	}

	vmRaw, err := base64.StdEncoding.DecodeString(vmPayloads[0])
	if err != nil {
		t.Fatalf("decode VMConfig payload: %v", err)
	}
	var vm struct {
		HypervisorType   string          `json:"HypervisorType"`
		HypervisorConfig json.RawMessage `json:"HypervisorConfig"`
		AgentConfig      json.RawMessage `json:"AgentConfig"`
	}
	if err := json.Unmarshal(vmRaw, &vm); err != nil {
		t.Fatalf("unmarshal decoded VMConfig %s: %v", vmRaw, err)
	}
	if vm.HypervisorType != "qemu" {
		t.Fatalf("HypervisorType = %q, want qemu", vm.HypervisorType)
	}
	// Must come from sb-mine (the PID match), not sb-other.
	if !strings.Contains(string(vm.HypervisorConfig), "qemu-mine") {
		t.Fatalf("HypervisorConfig = %s, want the sb-mine payload (PID matching picked the wrong sandbox)", vm.HypervisorConfig)
	}

	agentRaw, err := base64.StdEncoding.DecodeString(agentPayloads[0])
	if err != nil {
		t.Fatalf("decode AgentConfig payload: %v", err)
	}
	if compactJSONBytes(t, agentRaw) != `{"debug":true}` {
		t.Fatalf("decoded AgentConfig = %s, want persisted KataAgentConfig", agentRaw)
	}
}

// TestEmitVMConfig_NoMatchingPidEmitsNothing confirms a sandbox tree without
// a persist.json matching the QEMU pid emits no partial or empty markers:
// consumers treat the absence of the marker as "no adoption data", but an
// empty-payload marker would decode to garbage and fail downstream parsing.
func TestEmitVMConfig_NoMatchingPidEmitsNothing(t *testing.T) {
	// Not parallel: swaps sandboxpersist.Root.
	root := t.TempDir()
	withKataSBSRoot(t, root)

	writeSandboxPersist(t, root, "sb-a", 1111, "a")

	var buf bytes.Buffer
	emitVMConfig(4242, "", &buf)
	out := buf.String()

	for _, marker := range []string{"KATAMARAN_VMCONFIG_B64=", "KATAMARAN_AGENTCONFIG_B64="} {
		if got := markerLines(t, out, marker); len(got) != 0 {
			t.Fatalf("%s emitted despite no PID match: %v", marker, got)
		}
	}
}

// TestEmitVMConfig_ResolvedSandboxHint covers the direct-lookup path: when
// the caller already knows which sandbox owns the QEMU pid (resolvePodSandbox
// returns it), emitVMConfig must read that one persist.json rather than
// scanning every sandbox on the node. A stale hint must still fall back to
// the scan, so a hint that disagrees with the on-disk state cannot cost the
// migration its adoption data.
func TestEmitVMConfig_ResolvedSandboxHint(t *testing.T) {
	// Not parallel: swaps sandboxpersist.Root.
	root := t.TempDir()
	withKataSBSRoot(t, root)

	const qemuPID = 4242
	writeSandboxPersist(t, root, "sb-other", 9999, "other")
	writeSandboxPersist(t, root, "sb-mine", qemuPID, "mine")

	// A correct hint resolves to sb-mine's config, never sb-other's.
	var direct bytes.Buffer
	emitVMConfig(qemuPID, "sb-mine", &direct)
	markers := markerLines(t, direct.String(), "KATAMARAN_VMCONFIG_B64=")
	if len(markers) != 1 {
		t.Fatalf("hint path emitted %d VMCONFIG markers, want 1; stdout:\n%s", len(markers), direct.String())
	}
	if !strings.Contains(decodeMarker(t, markers[0]), "qemu-mine") {
		t.Fatalf("hint path emitted %s, want the sb-mine payload", decodeMarker(t, markers[0]))
	}

	// A hint naming a sandbox that does not exist falls back to the scan.
	var missing bytes.Buffer
	emitVMConfig(qemuPID, "sb-nonexistent", &missing)
	markers = markerLines(t, missing.String(), "KATAMARAN_VMCONFIG_B64=")
	if len(markers) != 1 {
		t.Fatalf("missing-sandbox hint emitted %d VMCONFIG markers, want the scan fallback to recover 1; stdout:\n%s",
			len(markers), missing.String())
	}
	if !strings.Contains(decodeMarker(t, markers[0]), "qemu-mine") {
		t.Fatalf("missing-sandbox fallback emitted %s, want the sb-mine payload", decodeMarker(t, markers[0]))
	}

	// A hint naming a real sandbox whose persist.json holds a different pid
	// is stale too, and must not emit that wrong sandbox's config.
	var wrongPID bytes.Buffer
	emitVMConfig(qemuPID, "sb-other", &wrongPID)
	markers = markerLines(t, wrongPID.String(), "KATAMARAN_VMCONFIG_B64=")
	if len(markers) != 1 {
		t.Fatalf("stale-pid hint emitted %d VMCONFIG markers, want 1 via fallback; stdout:\n%s", len(markers), wrongPID.String())
	}
	if !strings.Contains(decodeMarker(t, markers[0]), "qemu-mine") {
		t.Fatalf("stale-pid fallback emitted %s, want the sb-mine payload", decodeMarker(t, markers[0]))
	}
}

// decodeMarker base64-decodes one marker payload, failing the test on error.
func decodeMarker(t *testing.T, payload string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		t.Fatalf("decode marker payload: %v", err)
	}
	return string(raw)
}

// TestWriteMigrationMeta_EnrichesFromPersistJSON drives the dest-side
// adoption hand-off end to end: after RESUME, migration-meta.json written
// next to the QMP socket must carry the QEMU pid read from the sibling pid
// file plus HypervisorState/VMConfig/AgentConfig enriched from the node's
// persist.json: the fields the factory Watcher turns into a GetBaseVM
// offer. Without this enrichment the factory serves adoption-less VMs.
func TestWriteMigrationMeta_EnrichesFromPersistJSON(t *testing.T) {
	// Not parallel: swaps sandboxpersist.Root.
	root := t.TempDir()
	withKataSBSRoot(t, root)
	writeSandboxPersist(t, root, "sb-dest", 12345, "destnode")

	qmpDir := testutil.ShortTempDir(t)
	sockPath := filepath.Join(qmpDir, extraMonitorSocketName)
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		qmptest.QMPHandshake(conn)
		buf := make([]byte, 8192)
		for {
			n, readErr := conn.Read(buf)
			if readErr != nil {
				return
			}
			if strings.Contains(string(buf[:n]), "query-status") {
				_, _ = conn.Write([]byte(`{"return":{"status":"running"}}` + "\n"))
			} else {
				_, _ = conn.Write([]byte(`{"return":{}}` + "\n"))
			}
		}
	}()

	if err := os.WriteFile(filepath.Join(qmpDir, "pid"), []byte("12345\n"), 0o644); err != nil {
		t.Fatalf("seed pid file: %v", err)
	}

	// Not parallel: KATAMARAN_MIGRATION_ID is process env. Padded on
	// purpose: the writer trims like logging.SetupLogger, so the meta
	// file carries the joinable correlation ID the factory logs.
	t.Setenv("KATAMARAN_MIGRATION_ID", "  mig-orch-1  ")

	ctx := context.Background()
	client, err := qmp.NewClient(ctx, sockPath)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	writeMigrationMeta(ctx, DestConfig{QMPSocket: sockPath}, client)

	raw, err := os.ReadFile(filepath.Join(qmpDir, migrationmeta.MigrationMetaFile))
	if err != nil {
		t.Fatalf("read migration-meta.json: %v", err)
	}
	var meta migrationmeta.MigrationMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("unmarshal migration-meta.json %s: %v", raw, err)
	}
	if meta.ID != filepath.Base(qmpDir) {
		t.Errorf("id = %q, want sandbox dir name", meta.ID)
	}
	if meta.MigrationID != "mig-orch-1" {
		t.Errorf("migration_id = %q, want mig-orch-1 (trimmed KATAMARAN_MIGRATION_ID, distinct from sandbox id)", meta.MigrationID)
	}
	if meta.QEMUPid != 12345 {
		t.Errorf("qemu_pid = %d, want 12345 (adoption is skipped when this is zero)", meta.QEMUPid)
	}
	if meta.QMPSocket != sockPath {
		t.Errorf("qmp_socket = %q, want %q", meta.QMPSocket, sockPath)
	}
	if !strings.Contains(string(meta.VMConfig), "qemu-destnode") {
		t.Errorf("vm_config = %s, want payload enriched from local persist.json", meta.VMConfig)
	}
	if compactJSONBytes(t, meta.AgentConfig) != `{"debug":true}` {
		t.Errorf("agent_config = %s, want persisted KataAgentConfig", meta.AgentConfig)
	}
	// MarshalIndent reformats the embedded RawMessage, so compare compacted.
	if !strings.Contains(compactJSONBytes(t, meta.HypervisorState), `"Pid":12345`) {
		t.Errorf("hypervisor_state = %s, want persist.json HypervisorState passthrough", meta.HypervisorState)
	}
	// No leftover temp file from the atomic write.
	if _, err := os.Stat(filepath.Join(qmpDir, migrationmeta.MigrationMetaFile+".tmp")); !os.IsNotExist(err) {
		t.Error("atomic-write temp file was left behind next to migration-meta.json")
	}
}
