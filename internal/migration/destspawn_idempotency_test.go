package migration

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/testutil"
)

// TestSpawnReplayedQEMU_RerunConverges pins run-twice safety: a second
// spawnReplayedQEMU on the same cfg (in-pod dest retry) must not spawn a
// second virtiofsd+QEMU pair over the same sockets.
func TestSpawnReplayedQEMU_RerunConverges(t *testing.T) {
	// Not parallel: mutates package-level spawn/wait stubs and sandboxRoot.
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
		"-incoming", "tcp:[::]:4444",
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

	dstSandboxID := "katamaran-dest-test"
	dstSocket := filepath.Join(srcSandboxRoot, dstSandboxID, "extra-monitor.sock")
	dstVhostSock := filepath.Join(srcSandboxRoot, dstSandboxID, "vhost-fs.sock")
	spawns := 0
	prevSpawn := spawnDetachedProcess
	spawnDetachedProcess = func(name string, _ []string) (int64, error) {
		spawns++
		sock := dstVhostSock
		if strings.Contains(name, "qemu") {
			sock = dstSocket
		}
		if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
			return 0, err
		}
		return int64(spawns), createFakeSocket(sock)
	}
	t.Cleanup(func() { spawnDetachedProcess = prevSpawn })
	prevTap := setupTapIface
	setupTapIface = func(_ context.Context, _ string) error { return nil }
	t.Cleanup(func() { setupTapIface = prevTap })
	prevWait := waitForSocket
	waitForSocket = func(_ context.Context, _ string, _ time.Duration) error { return nil }
	t.Cleanup(func() { waitForSocket = prevWait })

	cfg := DestConfig{ReplayCmdlineFile: cmdlinePath, SandboxID: dstSandboxID}
	if err := spawnReplayedQEMU(context.Background(), &cfg); err != nil {
		t.Fatalf("first spawn: %v", err)
	}
	if spawns != 2 {
		t.Fatalf("first spawn spawned %d processes, want 2 (virtiofsd+qemu)", spawns)
	}
	if err := spawnReplayedQEMU(context.Background(), &cfg); err != nil {
		t.Fatalf("rerun spawn: %v", err)
	}
	if spawns != 2 {
		t.Fatalf("rerun spawned %d total processes, want 2: rerun must converge on the running QEMU", spawns)
	}
	if cfg.QMPSocket != dstSocket {
		t.Fatalf("cfg.QMPSocket = %q, want %q", cfg.QMPSocket, dstSocket)
	}
}
