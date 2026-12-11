package migration

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/testutil"
)

// TestSpawnReplayedQEMU_KillsVirtiofsdOnQEMUSpawnFailure pins the
// virtiofsd orphan: when QEMU spawn fails after virtiofsd is up, the
// attempt must kill virtiofsd instead of error-returning with it
// holding the vhost socket for the next retry.
func TestSpawnReplayedQEMU_KillsVirtiofsdOnQEMUSpawnFailure(t *testing.T) {
	// Not parallel: mutates package-level spawn/wait stubs and roots.
	tmpDir := testutil.ShortTempDir(t)
	srcSandboxRoot := filepath.Join(tmpDir, "vm")
	srcSandboxDir := filepath.Join(srcSandboxRoot, "src-uuid")
	if err := os.MkdirAll(srcSandboxDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cmdlinePath := filepath.Join(tmpDir, "cmdline")
	body := strings.Join([]string{
		"/opt/kata/bin/qemu-system-x86_64",
		"-name", "sandbox-src-uuid",
		"-qmp", "unix:" + srcSandboxDir + "/qmp.sock,server=on,wait=off",
	}, "\n") + "\n"
	if err := os.WriteFile(cmdlinePath, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	prevRoot := sandboxRoot
	sandboxRoot = srcSandboxRoot
	t.Cleanup(func() { sandboxRoot = prevRoot })
	prevShared := kataSharedSandboxRoot
	kataSharedSandboxRoot = filepath.Join(tmpDir, "kata-shared")
	t.Cleanup(func() { kataSharedSandboxRoot = prevShared })

	const virtiofsdPID int64 = 4242
	spawns := 0
	prevSpawn := spawnDetachedProcess
	spawnDetachedProcess = func(_ string, _ []string) (int64, error) {
		spawns++
		if spawns == 1 {
			return virtiofsdPID, nil
		}
		return 0, errors.New("exec qemu: boom")
	}
	t.Cleanup(func() { spawnDetachedProcess = prevSpawn })
	prevWait := waitForSocket
	waitForSocket = func(_ context.Context, _ string, _ time.Duration) error { return nil }
	t.Cleanup(func() { waitForSocket = prevWait })
	prevKill := killDetachedProcess
	var killed []int64
	killDetachedProcess = func(pid int64) { killed = append(killed, pid) }
	t.Cleanup(func() { killDetachedProcess = prevKill })
	prevTap := setupTapIface
	setupTapIface = func(_ context.Context, _ string) error { return nil }
	t.Cleanup(func() { setupTapIface = prevTap })

	cfg := DestConfig{ReplayCmdlineFile: cmdlinePath, SandboxID: "katamaran-dest-test"}
	if err := spawnReplayedQEMU(context.Background(), &cfg); err == nil {
		t.Fatal("spawnReplayedQEMU succeeded despite QEMU spawn failure")
	}
	if len(killed) != 1 || killed[0] != virtiofsdPID {
		t.Fatalf("killDetachedProcess calls = %v, want [%d] (virtiofsd orphaned)", killed, virtiofsdPID)
	}
	if cfg.replayVirtiofsdPID != 0 {
		t.Fatalf("cfg.replayVirtiofsdPID = %d, want 0 after kill", cfg.replayVirtiofsdPID)
	}
}
