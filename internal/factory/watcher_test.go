package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/migrationmeta"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestWatcherScanOffersMetadataAndConfigOnce(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := NewServer()
	watcher := NewWatcher(dir, srv)
	state := MigrationState{
		ID:              "mig-1",
		QEMUPid:         1234,
		VirtiofsdPid:    5678,
		HypervisorState: json.RawMessage(`{"pid":1234}`),
		CPU:             8,
		Memory:          4096,
		VMConfig:        json.RawMessage(`{"HypervisorType":"qemu"}`),
		AgentConfig:     json.RawMessage(`{"Debug":true}`),
	}
	writeMigrationMeta(t, dir, "sandbox-a", state)

	watcher.scan()
	assertStatus(t, srv, []wantVMStatus{{pid: 1234, cpu: 8, memory: 4096}})

	cfg, err := srv.Config(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("Config after scan: %v", err)
	}
	if !bytes.Equal(cfg.Data, state.VMConfig) {
		t.Fatalf("Config.Data = %s, want %s", cfg.Data, state.VMConfig)
	}
	if !bytes.Equal(cfg.AgentConfig, state.AgentConfig) {
		t.Fatalf("Config.AgentConfig = %s, want %s", cfg.AgentConfig, state.AgentConfig)
	}

	got, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetBaseVM after scan: %v", err)
	}
	assertVM(t, got, state)

	watcher.scan()
	assertStatus(t, srv, nil)
}

// TestWatcherScanReoffersRewrittenMetadata pins the republish contract: the
// dest sandbox directory is reused, so a later migration rewrites the same
// migration-meta.json in place. The watcher must offer the new VM, and must
// not offer it again when the rewrite carries identical bytes.
func TestWatcherScanReoffersRewrittenMetadata(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := NewServer()
	watcher := NewWatcher(dir, srv)

	first := MigrationState{ID: "first", QEMUPid: 1, CPU: 1, Memory: 1024}
	second := MigrationState{ID: "second", QEMUPid: 2, CPU: 2, Memory: 2048}
	writeMigrationMeta(t, dir, "sandbox-reused", first)
	watcher.scan()
	assertStatus(t, srv, []wantVMStatus{{pid: 1, cpu: 1, memory: 1024}})

	got, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetBaseVM first: %v", err)
	}
	assertVM(t, got, first)

	// Same bytes rewritten in place are the same migration, not a new one.
	writeMigrationMeta(t, dir, "sandbox-reused", first)
	watcher.scan()
	assertStatus(t, srv, nil)

	// A different payload at the same path is a new migration and must be
	// offered exactly once. Status only reports queue depth, so the first
	// offer has to be consumed before the second scan: otherwise a scan
	// that offers the same VM again still shows one queued entry and the
	// duplicate is invisible.
	writeMigrationMeta(t, dir, "sandbox-reused", second)
	watcher.scan()
	got, err = srv.GetBaseVM(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetBaseVM second: %v", err)
	}
	assertVM(t, got, second)

	watcher.scan()
	if _, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("second scan re-offered an unchanged migration: %v", err)
	}
}

func TestWatcherScanIgnoresInvalidMetadata(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := NewServer()
	watcher := NewWatcher(dir, srv)
	sandboxDir := filepath.Join(dir, "sandbox-b")
	if err := os.Mkdir(sandboxDir, 0o755); err != nil {
		t.Fatalf("mkdir sandbox: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sandboxDir, migrationmeta.MigrationMetaFile), []byte(`{"id":`), 0o600); err != nil {
		t.Fatalf("write invalid metadata: %v", err)
	}

	watcher.scan()
	assertStatus(t, srv, nil)
}

func TestWatcherScanProcessesRecreatedSandboxPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := NewServer()
	watcher := NewWatcher(dir, srv)

	first := MigrationState{ID: "first", QEMUPid: 1, VirtiofsdPid: 11, HypervisorState: json.RawMessage(`{"id":"first"}`)}
	second := MigrationState{ID: "second", QEMUPid: 2, VirtiofsdPid: 22, HypervisorState: json.RawMessage(`{"id":"second"}`)}
	writeMigrationMeta(t, dir, "sandbox-c", first)
	watcher.scan()
	assertStatus(t, srv, []wantVMStatus{{pid: 1}})

	got, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetBaseVM first: %v", err)
	}
	assertVM(t, got, first)

	if err := os.RemoveAll(filepath.Join(dir, "sandbox-c")); err != nil {
		t.Fatalf("remove sandbox: %v", err)
	}
	watcher.scan()

	writeMigrationMeta(t, dir, "sandbox-c", second)
	watcher.scan()
	assertStatus(t, srv, []wantVMStatus{{pid: 2}})
	got, err = srv.GetBaseVM(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetBaseVM second: %v", err)
	}
	assertVM(t, got, second)
}

// TestWatcherScanErrorsAdvanceCounter pins the metrics side of the
// transient-log throttle: every failing scan must advance fScanErrors
// even while its log line stays at Debug, so a blind watcher is visible
// in the shutdown counters before it escalates.
func TestWatcherScanErrorsAdvanceCounter(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer()
	watcher := NewWatcher(dir, srv)

	broken := filepath.Join(dir, "sandbox-broken", migrationmeta.MigrationMetaFile)
	if err := os.MkdirAll(broken, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", broken, err)
	}
	before := fScanErrors.Value()
	watcher.scan()
	watcher.scan()
	if got, want := fScanErrors.Value(), before+2; got != want {
		t.Fatalf("watch scan error counter = %d, want %d after 2 failing scans", got, want)
	}
	if err := os.RemoveAll(filepath.Join(dir, "sandbox-broken")); err != nil {
		t.Fatalf("remove broken sandbox: %v", err)
	}
	watcher.scan()
	if got := fScanErrors.Value(); got != before+2 {
		t.Fatalf("clean scan advanced the error counter to %d, want %d", got, before+2)
	}
}

// A sandbox whose migration-meta.json cannot be read fails on every poll
// for as long as it stays broken. The scan must not re-log the failure at
// WARN on every tick (that noise trains operators to ignore warnings), and
// the escalation counter must reset once the offending path is gone.
func TestWatcherScanThrottlesRepeatedReadFailures(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer()
	watcher := NewWatcher(dir, srv)

	// A directory where a file is expected makes os.ReadFile fail with EISDIR
	// for every user, including root, so the test does not depend on
	// permission bits being enforced.
	broken := filepath.Join(dir, "sandbox-broken", migrationmeta.MigrationMetaFile)
	if err := os.MkdirAll(broken, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", broken, err)
	}

	// Not parallel: replaces the process-global slog default, so a
	// parallel sibling could interleave its logs into the buffer below
	// and either fake the WARN line or drown the throttling assertion.
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for i := 1; i <= 9; i++ {
		watcher.scan()
		if got, want := watcher.consecutiveErrors, i; got != want {
			t.Fatalf("consecutiveErrors after %d scans = %d, want %d", i, got, want)
		}
	}
	if got := logs.String(); strings.Contains(got, "level=WARN") {
		t.Fatalf("scan failures escalated to WARN before the 10th occurrence:\n%s", got)
	}

	watcher.scan()
	if got, want := watcher.consecutiveErrors, 10; got != want {
		t.Fatalf("consecutiveErrors = %d, want %d", got, want)
	}
	if !strings.Contains(logs.String(), "level=WARN") {
		t.Fatalf("10th consecutive scan failure did not log at WARN:\n%s", logs.String())
	}

	if err := os.RemoveAll(filepath.Join(dir, "sandbox-broken")); err != nil {
		t.Fatalf("remove broken sandbox: %v", err)
	}
	watcher.scan()
	if got := watcher.consecutiveErrors; got != 0 {
		t.Fatalf("consecutiveErrors after a clean scan = %d, want 0", got)
	}
}

func writeMigrationMeta(t *testing.T, root, sandbox string, state MigrationState) {
	t.Helper()

	sandboxDir := filepath.Join(root, sandbox)
	if err := os.MkdirAll(sandboxDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", sandboxDir, err)
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal migration state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sandboxDir, migrationmeta.MigrationMetaFile), data, 0o600); err != nil {
		t.Fatalf("write migration metadata: %v", err)
	}
}

// TestWatcherScanRetractsOfferWhenSourceDisappears pins the queue
// invalidation the watcher's seen-set pruning previously lacked: a
// sandbox removed while its VM is still queued must retract the offer
// immediately, not leave a dead-QEMU (possibly pid-reused) entry
// adoptable until TTL expiry.
func TestWatcherScanRetractsOfferWhenSourceDisappears(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := NewServer()
	watcher := NewWatcher(dir, srv)

	writeMigrationMeta(t, dir, "sandbox-gone", MigrationState{ID: "gone-1", QEMUPid: 4242, CPU: 2, Memory: 2048})
	watcher.scan()
	assertStatus(t, srv, []wantVMStatus{{pid: 4242, cpu: 2, memory: 2048}})

	if err := os.RemoveAll(filepath.Join(dir, "sandbox-gone")); err != nil {
		t.Fatalf("remove sandbox: %v", err)
	}
	watcher.scan()
	assertStatus(t, srv, nil)
}

// TestWatcherScanRetractsSupersededOfferOnRepublish: the same path
// republished with a new migration ID must retract the old offer
// before the new one is queued, so FIFO order cannot hand out the
// superseded entry first.
func TestWatcherScanRetractsSupersededOfferOnRepublish(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := NewServer()
	watcher := NewWatcher(dir, srv)

	writeMigrationMeta(t, dir, "sandbox-repub", MigrationState{ID: "old-1", QEMUPid: 1111, CPU: 1, Memory: 1024})
	watcher.scan()
	// Different size so the stat fast path cannot mask the rewrite
	// when both writes land inside one mtime tick.
	writeMigrationMeta(t, dir, "sandbox-repub", MigrationState{ID: "new-22", QEMUPid: 22222, CPU: 2, Memory: 2048})
	watcher.scan()
	assertStatus(t, srv, []wantVMStatus{{pid: 22222, cpu: 2, memory: 2048}})
}
