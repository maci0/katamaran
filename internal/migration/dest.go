package migration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/maci0/katamaran/internal/adopt"
	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/migcontract"
	"github.com/maci0/katamaran/internal/migrationmeta"
	"github.com/maci0/katamaran/internal/qmp"
	"github.com/maci0/katamaran/internal/sandboxpersist"
)

// memBytesPerMiB is the divisor for the query-memory-size bytes -> meta
// Memory (MiB) conversion below. The division floors: a size that is not a
// whole MiB count reports the whole MiB only.
const memBytesPerMiB = 1024 * 1024

const uint32Max = 1<<32 - 1

// uint32FromPositive reports whether v fits a uint32 meta field (CPU count,
// memory MiB). QMP answers are parsed into int/int64 with no range bound,
// so an out-of-range value is dropped (zero, like a failed query) instead
// of wrapping silently into a small count.
func uint32FromPositive(v int64) (uint32, bool) {
	if v <= 0 || v > uint32Max {
		return 0, false
	}
	return uint32(v), true
}

// RunDestination prepares the destination node for incoming live migration.
//
// Deferred cleanups ensure the qdisc and NBD server are released on any early
// return, preventing resource leaks. They are disarmed on the success path by
// setting the corresponding guard bool to false.
//
// If tapNetns is non-empty, all tc commands are executed inside the given
// network namespace via nsenter (e.g. "/proc/PID/ns/net"). This supports
// scenarios where the tap interface lives in a different namespace than
// the katamaran process (e.g. helper pod approach for manual destination QEMU).
//
// Sequentially it:
//  1. Installs a tc sch_plug qdisc on the tap interface in pass-through mode
//     (sch_plug defaults to buffering, so we immediately release_indefinite;
//     skipped if tapIface is empty or the interface does not exist)
//  2. Configures multifd capabilities (if enabled) and opens an incoming
//     migration listener via QMP migrate-incoming
//  3. Starts an NBD server for storage mirroring (unless shared-storage mode)
//  4. Plugs the network queue to catch in-flight packets (skipped if no qdisc installed)
//  5. Waits for the RESUME event (unconditional)
//  6. Flushes all buffered packets via release_indefinite (skipped if no qdisc installed)
//  7. Stops the NBD server (unless shared-storage mode)
//  8. Sends Gratuitous ARP via QEMU announce-self (correct guest MAC);
//     a failure here is logged and does not fail the migration
//  9. Writes migration-meta.json for the factory server (best-effort)
//  10. Re-parents the migrated QEMU into the katamaran-adopted cgroup so it
//     survives this container's exit (best-effort; see surviveContainerExit)
func RunDestination(ctx context.Context, cfg DestConfig) (retErr error) {
	// Stamp dest pod identity onto every log line for this migration so
	// operators can correlate the whole destination flow in aggregated logs.
	// One migration runs per process, so mutating the default logger is safe.
	if cfg.DestPodName != "" {
		slog.SetDefault(slog.Default().With("role", "dest", "dest_pod", cfg.DestPodName, "namespace", cfg.DestPodNamespace))
		_, res, err := resolvePodSandbox(ctx, cfg.DestPodNamespace, cfg.DestPodName)
		if err != nil {
			slog.Error("Resolve destination pod failed", "dest_pod", cfg.DestPodName, "namespace", cfg.DestPodNamespace, "error", err)
			return err
		}
		// Override both an empty QMPSocket and the templated default,
		// since the orchestrator can't know the real sandbox UUID up front
		// and bakes the well-known placeholder into the dest Job spec.
		cfg.QMPSocket = overrideQMPSocket(cfg.QMPSocket, migcontract.DestDefaultQMPSocket, res.Sandbox)
		// Pod mode resolves QMP from the pod; derive the tap/netns the
		// same way so the documented zero-drop sch_plug buffering runs
		// instead of silently skipping ("No TAP interface specified").
		// Explicit --tap/--tap-netns win; the sandbox tap is tap0_kata
		// inside the QEMU PID's netns.
		if cfg.TapIface == "" {
			cfg.TapIface = DefaultTapIface
		}
		if cfg.TapNetns == "" && res.PID > 0 {
			cfg.TapNetns = filepath.Join("/proc", strconv.Itoa(res.PID), "ns", "net")
		}
	}

	// Validate all cheap config invariants before any side effects. In
	// replay mode the spawn below fetches the cmdline from the apiserver,
	// copies a multi-hundred-MB nvdimm image, creates the tap device,
	// starts virtiofsd and launches QEMU; none of that should happen only
	// to fail on a regex-level config error afterwards. The CLI runs the
	// same check so a bad value exits 2 rather than reaching this point.
	if err := ValidateDestConfig(cfg); err != nil {
		return err
	}

	// If a captured source cmdline is supplied, spawn the destination QEMU
	// ourselves with -incoming defer before connecting to QMP. This bypasses
	// Kata's sandbox lifecycle (which kills VMs that don't connect via vsock
	// within dial_timeout, incompatible with -incoming).
	// spawnReplayedQEMU mutates cfg.QMPSocket to point at the spawned QEMU's
	// monitor; pod-resolver overrides above are intentionally superseded.
	//
	// Two delivery modes for the cmdline:
	//
	//   --replay-cmdline-from-pod <ns>/<pod>: dest binary fetches the
	//   source pod's log via the in-cluster apiserver, scans for the
	//   KATAMARAN_CMDLINE_B64 marker, decodes it, writes to a local
	//   tmp file, and falls through to the file-based replay path below.
	//
	//   --replay-cmdline <path>: file-based mode, kept for manual
	//   testing where the file is staged out-of-band (e.g.
	//   deploy/migrate.sh's kubectl-cp shuffle).
	if cfg.ReplayCmdlineFromPod != "" {
		path, err := fetchCmdlineFromPodLog(ctx, cfg.ReplayCmdlineFromPod)
		if err != nil {
			return fmt.Errorf("replay-cmdline-from-pod: %w", err)
		}
		cfg.ReplayCmdlineFile = path
		// The file is our own temp artifact (spawnReplayedQEMU reads it
		// exactly once to build QEMU's argv) living on a node-wide
		// hostPath that outlives this pod; remove it when we're done so
		// repeated migrations don't accumulate stale cmdlines there.
		// User-staged --replay-cmdline files are never touched.
		defer func() {
			if rmErr := os.Remove(path); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Warn("Failed to remove temporary cmdline file", "path", path, "error", rmErr)
			}
		}()
	}
	if cfg.ReplayCmdlineFile != "" {
		if err := spawnReplayedQEMU(ctx, &cfg); err != nil {
			return fmt.Errorf("replay source QEMU cmdline: %w", err)
		}
	}

	destStart := migrationNow()
	defer func() {
		if retErr != nil {
			slog.Error("Destination setup failed", "error", retErr, "duration_ms", logging.DurationMS(migrationNow().Sub(destStart)))
		}
	}()

	slog.Info("Setting up destination node",
		"qmp_socket", cfg.QMPSocket,
		"tap_iface", cfg.TapIface,
		"tap_netns", cfg.TapNetns,
		"shared_storage", cfg.SharedStorage,
		"multifd_channels", cfg.MultifdChannels,
		"drive_ids", cfg.DriveIDs,
	)

	// Install sch_plug qdisc in pass-through mode.
	qdiscInstalled := false
	tapIface := cfg.TapIface
	tapNetns := cfg.TapNetns
	if tapIface != "" {
		slog.Info("Preparing network queue", "tap_iface", tapIface)

		// Check interface exists (in netns if specified, else locally).
		ifaceErr := runCmdInNetns(ctx, tapNetns, "ip", "link", "show", tapIface)
		if ifaceErr != nil {
			slog.Warn("TAP interface not found, skipping network queue setup", "tap_iface", tapIface, "error", ifaceErr)
		} else {
			// Idempotency: clear any existing qdisc on this interface before adding.
			cctx, ccancel := cleanupCtx(ctx)
			if err := runCmdInNetns(cctx, tapNetns, "tc", "qdisc", "del", "dev", tapIface, "root"); err != nil {
				// Expected to fail if no qdisc exists (first run).
				slog.Debug("Pre-clearing qdisc (expected if none exists)", "tap_iface", tapIface, "error", err)
			}
			ccancel()

			if err := runCmdInNetns(ctx, tapNetns, "tc", "qdisc", "add", "dev", tapIface, "root", "plug", "limit", plugQdiscLimit); err != nil {
				return fmt.Errorf("failed to add plug qdisc on %s (is sch_plug available?): %w", tapIface, err)
			}
			if err := runCmdInNetns(ctx, tapNetns, "tc", "qdisc", "change", "dev", tapIface, "root", "plug", "release_indefinite"); err != nil {
				cctx, ccancel := cleanupCtx(ctx)
				cleanupErr := runCmdInNetns(cctx, tapNetns, "tc", "qdisc", "del", "dev", tapIface, "root")
				ccancel()
				return errors.Join(fmt.Errorf("failed to release plug qdisc on %s, removing it: %w", tapIface, err), cleanupErr)
			}
			qdiscInstalled = true
			slog.Info("Network queue installed (pass-through, not plugged yet)", "tap_iface", tapIface)
		}
	} else {
		slog.Info("No TAP interface specified, skipping network queue setup")
	}

	// Deferred cleanup: remove qdisc on any early return to prevent leaking it.
	// Disarmed on the success path by setting qdiscInstalled = false.
	defer func() {
		if qdiscInstalled {
			cctx, ccancel := cleanupCtx(ctx)
			defer ccancel()
			if err := runCmdInNetns(cctx, tapNetns, "tc", "qdisc", "del", "dev", tapIface, "root"); err != nil {
				slog.Warn("Failed to remove qdisc", "tap_iface", tapIface, "error", err)
			}
		}
	}()

	client, err := qmp.NewClient(ctx, cfg.QMPSocket)
	if err != nil {
		return fmt.Errorf("connecting to destination QMP: %w", err)
	}
	defer func() {
		if err := client.Close(); err != nil {
			slog.Warn("Failed to close QMP client", "error", err)
		}
	}()

	// Configure migration capabilities and open incoming listener.
	// Capabilities must match the source's; otherwise the migration handshake
	// fails with "Failed to peek at channel" or similar magic-mismatch errors.
	caps := migrationCapabilities(cfg.MultifdChannels)
	if _, err = client.Execute(ctx, "migrate-set-capabilities", qmp.MigrateSetCapabilitiesArgs{
		Capabilities: caps,
	}); err != nil {
		return fmt.Errorf("setting destination migration capabilities: %w", err)
	}
	if cfg.MultifdChannels > 0 {
		if _, err = client.Execute(ctx, "migrate-set-parameters", qmp.MigrateSetParametersArgs{
			MultifdChannels: int64(cfg.MultifdChannels),
		}); err != nil {
			return fmt.Errorf("setting destination migration parameters: %w", err)
		}
		slog.Info("Multifd enabled on destination", "channels", cfg.MultifdChannels)
	}

	// Starting QEMU with -incoming is incompatible with Kata's sandbox lifecycle
	// (Kata kills the QEMU because kata-agent never connects via vsock in
	// incoming mode), so we use a QMP command on the already-running instance.
	incomingURI := fmt.Sprintf("tcp:[::]:%s", ramMigrationPort)
	slog.Info("Opening incoming migration listener", "uri", incomingURI)
	if _, err = client.Execute(ctx, "migrate-incoming", qmp.MigrateArgs{URI: incomingURI}); err != nil {
		return fmt.Errorf("configuring incoming migration listener: %w", err)
	}
	slog.Info("Incoming migration listener ready", "uri", incomingURI)

	nbdStarted := false
	if !cfg.SharedStorage {
		// Start NBD server to receive storage mirroring from the source.
		slog.Info("Starting NBD server for storage migration", "drives", len(cfg.DriveIDs))
		if _, err := client.Execute(ctx, "nbd-server-stop", nil); err != nil {
			slog.Debug("Pre-clearing NBD server (expected if none exists)", "error", err)
		}

		if _, err = client.Execute(ctx, "nbd-server-start", qmp.NBDServerStartArgs{
			Addr: qmp.NBDServerAddr{
				Type: "inet",
				Data: qmp.NBDServerAddrData{
					Host: "::",
					Port: nbdPort,
				},
			},
		}); err != nil {
			return fmt.Errorf("starting NBD server: %w", err)
		}
		nbdStarted = true

		defer func() {
			if nbdStarted {
				cctx, ccancel := cleanupCtx(ctx)
				defer ccancel()
				if _, stopErr := client.Execute(cctx, "nbd-server-stop", nil); stopErr != nil {
					slog.Warn("Deferred NBD server stop failed", "error", stopErr)
				}
			}
		}()

		for _, driveID := range cfg.DriveIDs {
			if _, err = client.Execute(ctx, "nbd-server-add", qmp.NBDServerAddArgs{
				Device:   driveID,
				Writable: true,
			}); err != nil {
				return fmt.Errorf("adding NBD export for drive %q: %w", driveID, err)
			}
			slog.Info("NBD export added", "drive_id", driveID)
		}
		slog.Info("NBD server listening", "addr", "[::]", "port", nbdPort, "exports", len(cfg.DriveIDs))
	} else {
		slog.Info("Shared storage mode: skipping NBD server setup")
	}

	// Plug before waiting for RESUME so in-flight packets are buffered
	// rather than dropped while the VM is stopped at the source.
	//
	// In a production orchestrator, this would be triggered via an RPC callback
	// when the source emits its STOP event. In this standalone tool, we plug
	// proactively before waiting for RESUME.
	if qdiscInstalled {
		if err := runCmdInNetns(ctx, tapNetns, "tc", "qdisc", "change", "dev", tapIface, "root", "plug", "block"); err != nil {
			return fmt.Errorf("failed to plug network queue on %s: %w", tapIface, err)
		}
		slog.Info("Network queue plugged. Buffering in-flight packets", "tap_iface", tapIface)
	}

	// Wait for the destination VM to resume. The wait budget
	// (resumeWaitTimeout) covers the source's full storage-sync + RAM
	// phase budgets, so large migrations are never aborted from this end;
	// the source's own timeouts remain the stall detector.
	slog.Info("Waiting for QEMU RESUME event")
	if err = client.WaitForEvent(ctx, "RESUME", resumeWaitTimeout); err != nil {
		return fmt.Errorf("waiting for RESUME event: %w", err)
	}
	if qdiscInstalled {
		slog.Info("VM resumed. Flushing buffered packets")
	} else {
		slog.Info("VM resumed")
	}

	// Unplug the queue, flushing all buffered packets into the now-running VM.
	// Only disarm the deferred cleanup if the unplug succeeds. If it fails,
	// the qdisc is still in "plugged" state and the deferred cleanup must
	// remove it so the VM's network isn't left permanently blocked.
	if qdiscInstalled {
		if err := runCmdInNetns(ctx, tapNetns, "tc", "qdisc", "change", "dev", tapIface, "root", "plug", "release_indefinite"); err != nil {
			return fmt.Errorf("failed to unplug network queue on %s: %w", tapIface, err)
		}
		slog.Info("Queue unplugged. Buffered packets delivered. Zero drops achieved")
		// Disarm qdisc deferred cleanup: we've successfully flushed and the
		// qdisc will be naturally removed when the tap interface is torn down.
		qdiscInstalled = false
	}

	if !cfg.SharedStorage {
		// Stop the NBD server (storage migration is complete).
		// Disarm the deferred cleanup only if the explicit stop succeeds;
		// on failure the deferred nbd-server-stop below retries against
		// the still-armed guard so a writable NBD export is not left
		// listening for the rest of the VM's lifetime.
		cctx, ccancel := cleanupCtx(ctx)
		defer ccancel()
		if _, err := client.Execute(cctx, "nbd-server-stop", nil); err != nil {
			slog.Warn("Failed to stop NBD server; deferred cleanup will retry", "error", err)
		} else {
			slog.Info("NBD server stopped")
			nbdStarted = false
		}
	}

	// Broadcast Gratuitous ARP via QEMU's announce-self command.
	// Unlike host-side arping (which sends the host tap MAC), announce-self
	// emits GARP/RARP from the guest's actual MAC address on all NICs,
	// ensuring switches learn the correct port-to-MAC binding.
	// With OVN-based CNIs (OVN-Kubernetes, Kube-OVN), OVN handles port-chassis rebinding automatically.
	// For other CNIs (Cilium, Calico, Flannel), GARP accelerates convergence.
	//
	// Best-effort: by this point RESUME has fired, the packet queue is
	// flushed and NBD is stopped; the migration itself is done and the VM
	// is live here. Failing the whole dest job on a cosmetic convergence
	// accelerator would mark a completed migration Failed AND skip
	// writeMigrationMeta/surviveContainerExit below, killing the migrated
	// VM when this container exits.
	slog.Info("Broadcasting Gratuitous ARP via QEMU announce-self")
	garpCtx, garpCancel := cleanupCtx(ctx)
	defer garpCancel()
	if _, err := client.Execute(garpCtx, "announce-self", qmp.AnnounceSelfArgs{
		Initial: garpInitialMS,
		Max:     garpMaxMS,
		Rounds:  garpRounds,
		Step:    garpStepMS,
	}); err != nil {
		slog.Warn("GARP announce-self failed; continuing (L2 switch convergence may be slower)", "error", err)
	} else {
		slog.Info("GARP announce-self scheduled", "rounds", garpRounds)
	}

	slog.Info("Destination setup complete", "duration_ms", logging.DurationMS(migrationNow().Sub(destStart)))

	// Best-effort: write migration-meta.json so the factory server can
	// adopt this VM. Failures are logged but never fail the migration.
	writeMigrationMeta(ctx, cfg, client)

	// Best-effort: re-parent the migrated QEMU out of the dest job
	// container's cgroup so the VM survives this container's exit.
	// See surviveContainerExit for the rationale and for how the
	// katamaran-adopted shim consumes the surviving cgroup.
	surviveContainerExit(cfg.QMPSocket, cfg.replayQEMUPID)

	return nil
}

// surviveContainerExit moves the QEMU process at <qmpDir>/pid out of
// the current container's cgroup so it isn't SIGKILL'd when the dest
// job's container exits (cgroup destruction kills every process
// remaining in it). Step 1 of Approach E (process re-parenting). The
// surviving QEMU is picked up from this cgroup by the katamaran-adopted
// containerd shim (cmd/containerd-shim-katamaran-adopted-v2), which
// exposes it as a containerd container for adoption pods. Without this
// step the migrated VM dies the moment the dest job container exits
// (~5 min after migration completes via the Job's TTL), so adoption
// can't even happen retrospectively.
//
// Mechanism (cgroup v2 unified hierarchy):
//
//  1. Read QEMU pid from <qmpDir>/pid (written by QEMU's -pidfile).
//  2. Create /sys/fs/cgroup/katamaran-adopted/<sandbox-id> (host
//     cgroup root is mounted into the dest container at /sys via the
//     hostPath volume). On a cgroup v1 host that mkdir succeeds on a
//     tmpfs, so the directory is probed for cgroup.controllers before
//     anything is written to it; without the probe the cgroup.procs
//     write would create a regular file the kernel never reads.
//  3. Write the QEMU pid into that cgroup's cgroup.procs file. The
//     kernel atomically removes the pid from its current cgroup and
//     places it in the new one.
//  4. Container exits, container's cgroup is destroyed, but QEMU's
//     new cgroup persists with no parent constraint (lives directly
//     under root).
//
// All errors are best-effort warnings: a failure here means the
// migration still succeeds operationally (source's VM is at the dest
// node, dest binary's tunnel was set up, the new pod can be created)
// but the migrated QEMU process won't survive long enough for a
// future adoption-shim to grab it. Logged at WARN so the operator
// can correlate "VM didn't survive past <time>" with the cgroup
// move failure.
func surviveContainerExit(qmpSocket string, replayQEMUPID int64) {
	pidPath := filepath.Join(filepath.Dir(qmpSocket), "pid")
	pidBytes, err := os.ReadFile(pidPath)
	var pid string
	if err != nil {
		// Replay mode spawns QEMU from this binary; the captured cmdline
		// may carry no -pidfile, so fall back to the spawned PID instead
		// of giving up on re-parenting the VM.
		if replayQEMUPID == 0 {
			slog.Warn("Cannot re-parent QEMU (pid file unreadable): VM will die at container exit",
				"path", pidPath, "error", err)
			return
		}
		pid = strconv.FormatInt(replayQEMUPID, 10)
	} else {
		pid = strings.TrimSpace(string(pidBytes))
	}
	if replayQEMUPID != 0 {
		pid = strconv.FormatInt(replayQEMUPID, 10)
	}
	if pid == "" {
		slog.Warn("Cannot re-parent QEMU: pid file empty", "path", pidPath)
		return
	}

	sandboxID := filepath.Base(filepath.Dir(qmpSocket))
	cgroupDir := filepath.Join(adoptedCgroupRoot, sandboxID)
	if err := os.MkdirAll(cgroupDir, 0o755); err != nil {
		slog.Warn("Cannot re-parent QEMU (cgroup mkdir failed): VM will die at container exit",
			"cgroup", cgroupDir, "error", err)
		return
	}

	procsPath := filepath.Join(cgroupDir, "cgroup.procs")
	if !isCgroupV2Dir(cgroupDir) {
		slog.Warn("Cannot re-parent QEMU: not a cgroup v2 hierarchy, VM will die at container exit",
			"cgroup", cgroupDir, "missing_marker", cgroupV2Marker,
			"hint", "the dest node must run the cgroup v2 unified hierarchy")
		return
	}
	if err := os.WriteFile(procsPath, []byte(pid+"\n"), 0o644); err != nil {
		slog.Warn("Cannot re-parent QEMU (cgroup.procs write failed): VM will die at container exit",
			"path", procsPath, "pid", pid, "error", err)
		return
	}
	slog.Info("Re-parented QEMU into surviving cgroup; VM will outlive dest container",
		"pid", pid, "cgroup", cgroupDir)

	// Move QEMU's KVM helper kernel threads to the same cgroup. Names
	// look like `kvm-nx-lpage-recovery-<qemu-pid>` (and `kvm-pit/<pid>`,
	// etc., depending on the QEMU build). Cgroup v2 keeps these in the
	// container's cgroup even after the userspace QEMU process is moved
	// out: they're spawned by the kernel for the QEMU's KVM ioctls,
	// not as children of QEMU. If they stay in the dying container's
	// cgroup, the cgroup is never empty, containerd never fires the
	// "container exited" event, the pod stays in Status:Running until
	// the Job's activeDeadlineSeconds elapses, and the migration CR
	// stays in phase=transferring until that timeout, even though the
	// migration itself succeeded and QEMU is happily running.
	moved := moveKVMHelperThreads(pid, procsPath)
	if moved > 0 {
		slog.Info("Moved KVM helper kernel threads to surviving cgroup", "qemu_pid", pid, "moved", moved)
	}
}

// moveKVMHelperThreads finds kernel-thread PIDs whose comm contains
// the QEMU pid (e.g. `kvm-nx-lpage-recovery-<qemupid>`) and moves
// them into the supplied cgroup.procs file. Returns the count of
// successfully moved threads. Best-effort; a per-thread cgroup write
// failure is logged and skipped (kernel-thread cgroup writes can fail
// under security policies and a stuck thread is recoverable when the
// container's cgroup is force-collected), because an unmoved thread
// is what keeps the dest pod Running until its Job deadline. A total
// /proc scan failure is logged so a stuck-in-Running pod has a visible
// cause.
func moveKVMHelperThreads(qemuPID, procsPath string) int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		slog.Warn("Cannot scan /proc for KVM helper threads; dest pod may stay Running until Job deadline",
			"qemu_pid", qemuPID, "error", err)
		return 0
	}
	suffix := []byte("-" + qemuPID)
	moved := 0
	// comm is TASK_COMM_LEN (16) bytes plus the trailing newline, so one
	// buffer covers every process and the walk allocates nothing per PID.
	// Reused across the whole scan: this runs once per migration but walks
	// every process on the node.
	var commBuf [32]byte
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		comm, ok := readProcComm(filepath.Join("/proc", e.Name(), "comm"), commBuf[:])
		if !ok {
			continue
		}
		// kvm-nx-lpage-recovery-<pid> is the common one observed in
		// live e2e (kernel ≥6.x). Match any kvm- helper whose name
		// ends in -<qemupid>. Both tests run on the raw buffer so the
		// overwhelming majority of processes never become a string.
		name, match := kvmHelperName(comm, suffix)
		if !match {
			continue
		}
		if err := os.WriteFile(procsPath, []byte(e.Name()+"\n"), 0o644); err != nil {
			// A thread left behind keeps the dest cgroup non-empty, which is
			// exactly the stuck-in-Running condition documented above and the
			// one an operator needs to see to act on it.
			slog.Warn("Cannot move KVM helper thread to surviving cgroup",
				"thread", e.Name(), "comm", string(name), "path", procsPath, "error", err)
			continue
		}
		moved++
	}
	return moved
}

// adoptedCgroupRoot is where surviveContainerExit moves migrated QEMU
// processes. var (not const) so a future test or alternate hierarchy
// path (cgroup v1 hosts, sysctl-restricted environments) can override
// it. The default comes from internal/adopt, the single definition the
// adopted shim reads; it targets cgroup v2 unified hierarchy under the
// host /sys/fs/cgroup tree, which the dest container mounts via its
// hostPath sys volume.
var adoptedCgroupRoot = adopt.CgroupRoot

// cgroupV2Marker is the file every cgroup v2 directory carries (it lists the
// controllers available to that cgroup). Its absence means the directory is
// an ordinary directory, e.g. on a cgroup v1 host where /sys/fs/cgroup is a
// tmpfs of per-controller trees: writing cgroup.procs there would create a
// regular file that the kernel never sees, and the QEMU would stay in the
// dying container cgroup with no error anywhere.
const cgroupV2Marker = "cgroup.controllers"

// isCgroupV2Dir reports whether dir is a directory in a cgroup v2 hierarchy.
func isCgroupV2Dir(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, cgroupV2Marker))
	return err == nil
}

// writeMigrationMeta writes a migration-meta.json file next to the QMP socket.
// The factory watcher picks this up and offers the VM to Kata shims via
// GetBaseVM. All errors are logged as warnings and never propagated.
func writeMigrationMeta(ctx context.Context, cfg DestConfig, client *qmp.Client) {
	sandboxID := filepath.Base(filepath.Dir(cfg.QMPSocket))
	meta := migrationmeta.MigrationMeta{
		ID:        sandboxID,
		QMPSocket: cfg.QMPSocket,
	}
	// Carry the orchestrator correlation ID (KATAMARAN_MIGRATION_ID, set on
	// every source/dest Job) into the meta file so the factory logs the same
	// migration_id the controller/dashboard emit instead of only the sandbox
	// dir name. Trimmed like logging.SetupLogger: a padded env value still
	// joins, a blank one adds nothing.
	if mid := strings.TrimSpace(os.Getenv("KATAMARAN_MIGRATION_ID")); mid != "" {
		meta.MigrationID = mid
	}

	// Read QEMU PID from the pid file next to the QMP socket. A missing or
	// unparseable pid file leaves meta.QEMUPid at zero, which silently breaks
	// factory adoption, so surface both failure modes so operators can correlate
	// "VM not adopted" with the underlying read/parse error.
	pidPath := filepath.Join(filepath.Dir(cfg.QMPSocket), "pid")
	if pidBytes, err := os.ReadFile(pidPath); err != nil {
		slog.Warn("Could not read QEMU pid file (factory adoption will be skipped)", "path", pidPath, "error", err)
	} else if pid, err := strconv.ParseInt(strings.TrimSpace(string(pidBytes)), 10, 64); err != nil {
		slog.Warn("Could not parse QEMU pid file (factory adoption will be skipped)", "path", pidPath, "error", err)
	} else {
		meta.QEMUPid = pid
	}
	// Replay mode spawns QEMU/virtiofsd from this binary, so the pid file
	// (written only by Kata's -pidfile, which the captured cmdline may not
	// carry) is not a reliable source; the spawned PIDs are exact.
	if cfg.replayQEMUPID != 0 {
		meta.QEMUPid = cfg.replayQEMUPID
	}
	if cfg.replayVirtiofsdPID != 0 {
		meta.VirtiofsdPid = cfg.replayVirtiofsdPID
	}

	// Query VM status via QMP (informational).
	if raw, err := client.Execute(ctx, "query-status", nil); err != nil {
		slog.Warn("Failed to query dest VM status after migration", "error", err)
	} else {
		slog.Info("Dest VM status after migration", "status", string(raw))
	}

	// CPU/Memory complete the meta pair the factory serves on GetBaseVM
	// (server.go Cpu/Memory fields, sibling tests seed 1024/2048 MB):
	// query-cpus-fast returns vCPU count, query-memory-size returns bytes,
	// converted to MB to match the proto's memory unit (tests: 1024, 2048).
	if raw, err := client.Execute(ctx, "query-cpus-fast", nil); err != nil {
		slog.Warn("Failed to query dest VM CPU count; migration meta will carry zero CPUs", "error", err)
	} else {
		var cpus struct {
			CPUs int `json:"cpus"`
		}
		if err := json.Unmarshal(raw, &cpus); err != nil {
			slog.Warn("Failed to parse dest VM CPU count; migration meta will carry zero CPUs", "error", err, "response", string(raw))
		} else if n, ok := uint32FromPositive(int64(cpus.CPUs)); ok {
			meta.CPU = n
		}
	}
	if raw, err := client.Execute(ctx, "query-memory-size", nil); err != nil {
		slog.Warn("Failed to query dest VM memory size; migration meta will carry zero memory", "error", err)
	} else {
		var mem struct {
			Size int64 `json:"size"`
		}
		if err := json.Unmarshal(raw, &mem); err != nil {
			slog.Warn("Failed to parse dest VM memory size; migration meta will carry zero memory", "error", err, "response", string(raw))
		} else if mem.Size > 0 {
			// Floor to whole MiB (explicit: a fractional MiB is not
			// reported), then range-check like the CPU count above.
			if n, ok := uint32FromPositive(mem.Size / memBytesPerMiB); ok {
				meta.Memory = n
			}
		}
	}

	// Try to load VMConfig from any sandbox persist.json on this node.
	// We scan all sandboxes, not just ours: VMConfig is the same across
	// all Kata pods on the same node (same Kata version + config).
	if persist := sandboxpersist.FindSandboxPersist(sandboxpersist.Root); persist != nil {
		if len(persist.HypervisorState) > 0 {
			meta.HypervisorState = persist.HypervisorState
		}
		if len(persist.Config.HypervisorConfig) > 0 {
			vmCfg, err := sandboxpersist.MarshalVMConfig(persist.Config.HypervisorType, persist.Config.HypervisorConfig, persist.Config.KataAgentConfig)
			if err != nil {
				slog.Warn("Cannot build VMConfig from sandbox persist.json; migration metadata will carry no VMConfig and factory adoption will fall back to cold start", "path", persist.Path, "error", err)
			} else {
				meta.VMConfig = vmCfg
				meta.AgentConfig = persist.Config.KataAgentConfig
			}
		}
		slog.Info("Loaded state from persist.json", "path", persist.Path)
	} else {
		// No persist.json locally, so try to fetch VMConfig from the source pod's log.
		srcRef := cfg.ReplayCmdlineFromPod
		if srcRef == "" {
			srcRef = cfg.SourcePodRef
		}
		if srcRef != "" {
			vmCfg, agentCfg := fetchVMConfigFromPodLog(ctx, srcRef)
			if len(vmCfg) > 0 {
				meta.VMConfig = vmCfg
				meta.AgentConfig = agentCfg
				slog.Info("Loaded VMConfig from source pod log", "ref", srcRef)
			}
		} else {
			slog.Info("No persist.json and no source pod ref for VMConfig")
		}
	}

	// Publish atomically and durably (temp in the same dir + fsync + rename +
	// directory fsync) so the factory watcher, which polls this directory from
	// another process, never reads a half-written file and a node crash cannot
	// leave an empty one behind.
	metaPath, err := migrationmeta.WriteMigrationMetaFile(filepath.Dir(cfg.QMPSocket), meta)
	if metaPath != "" {
		// A non-nil error alongside a path means the file is published but the
		// directory fsync failed: the watcher can still adopt it, and a crash
		// before the directory is flushed can lose the rename.
		slog.Info("Migration metadata written for factory adoption", "path", metaPath)
	}
	if err != nil {
		if metaPath == "" {
			slog.Warn("Failed to write migration metadata", "path", filepath.Join(filepath.Dir(cfg.QMPSocket), migrationmeta.MigrationMetaFile), "error", err)
		} else {
			slog.Warn("Migration metadata published but not flushed to stable storage", "path", metaPath, "error", err)
		}
	}
}

// kvmHelperPrefix is the start of every KVM helper kernel thread's comm
// (kvm-nx-lpage-recovery-<pid>, kvm-pit/<pid>, ...).
var kvmHelperPrefix = []byte("kvm-")

// readProcComm reads a /proc/<pid>/comm file into buf and returns the bytes
// read. comm is at most TASK_COMM_LEN (16) bytes plus a newline, so a small
// buf always holds it and the read never allocates. The returned slice aliases
// buf and is valid only until the next call with the same buf. ok is false
// when the process vanished between the directory read and the open, the
// normal case for a short-lived process during a full /proc walk.
func readProcComm(path string, buf []byte) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	n, err := f.Read(buf)
	if n == 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return nil, false
	}
	return buf[:n], true
}

// kvmHelperName reports comm with its trailing newline removed when it names a
// KVM helper thread for suffix, which is "-<qemu pid>". Both comparisons run
// on the raw bytes so a /proc walk never allocates a string for the processes
// that do not match.
func kvmHelperName(comm, suffix []byte) ([]byte, bool) {
	name := bytes.TrimRight(comm, "\n")
	if !bytes.HasPrefix(name, kvmHelperPrefix) || !bytes.HasSuffix(name, suffix) {
		return nil, false
	}
	return name, true
}
