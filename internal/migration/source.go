package migration

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/maci0/katamaran/internal/migcontract"
	"io"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"

	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/qmp"
	"github.com/maci0/katamaran/internal/sandboxpersist"
)

// Sentinel errors for migration terminal states.
var (
	errMigrationFailed    = errors.New("migration failed")
	errMigrationCancelled = errors.New("migration cancelled")
)

// Test injection points for the pod-resolver flow. Production code uses
// LookupPodIP and realProc{}; tests swap these to stub apiserver / procfs.
var (
	lookupPodIP        = LookupPodIP
	procImpl    procFS = realProc{}
	sandboxRoot        = "/run/vc/vm"
)

// migrationClock reads the wall clock for the migration poll loops'
// elapsed-budget and stall decisions (waitForStorageSync appear/throughput
// stamps, waitForMigrationComplete stall grace, RunSource elapsed logs).
// Production is time.Now (virtualized by testing/synctest bubbles that
// wrap the whole run). A non-synctest replay substitutes a scripted
// clock so the same QMP script makes the same appear/stall decisions
// byte-for-byte instead of flipping on how long the scheduler stalled
// between polls. Nil means time.Now, in-package only, same shape as
// measureRTTFunc.
// migrationClockFn is the atomic holder: migrationNow is read from the
// poll loops and from spawnDetachedProcess's monitor goroutine while
// replay tests swap the clock, so a plain func variable races (torn /
// stale read) even when the swap happens after the main run returns.
var migrationClockFn atomic.Value // stores func() time.Time

func migrationNow() time.Time {
	if f, ok := migrationClockFn.Load().(func() time.Time); ok && f != nil {
		return f()
	}
	return time.Now()
}

func setMigrationClock(clock func() time.Time) {
	if clock == nil {
		migrationClockFn.Store(func() time.Time { return time.Now() })
		return
	}
	migrationClockFn.Store(clock)
}

func getMigrationClock() func() time.Time {
	if f, ok := migrationClockFn.Load().(func() time.Time); ok {
		return f
	}
	return nil
}

// withMigrationClock swaps the migration clock and returns a restore func.
// Safe to call while migrationNow runs concurrently. Tests should still
// not run parallel against each other: two scripted clocks would fight
// over the single holder, which is a test-design error, not a data race.
func withMigrationClock(clock func() time.Time) func() {
	prev := getMigrationClock()
	setMigrationClock(clock)
	return func() { setMigrationClock(prev) }
}

// errQueryDecode marks a query-migrate reply that arrived but could not be
// parsed as JSON, a protocol-level fault, distinct from a transport error.
var errQueryDecode = errors.New("decode query-migrate response")

// queryMigrateInfo executes query-migrate and decodes the MigrateInfo reply.
// Typed ExecuteInto: this runs every 1s for the whole migration, so the
// reply is decoded in the one envelope pass instead of Execute's
// RawMessage copy plus a second Unmarshal here.
func queryMigrateInfo(ctx context.Context, client *qmp.Client) (qmp.MigrateInfo, error) {
	var info qmp.MigrateInfo
	if err := client.ExecuteInto(ctx, "query-migrate", nil, &info); err != nil {
		if qmp.IsDecodeError(err) {
			return qmp.MigrateInfo{}, fmt.Errorf("%w: %v", errQueryDecode, err)
		}
		return qmp.MigrateInfo{}, err
	}
	return info, nil
}

// resolveSourcePod resolves pod-mode configuration before any QMP work:
// it fills cfg.VMIP and cfg.QMPSocket from the live sandbox state and
// returns the resolved QEMU PID.
// resolveSourcePod resolves pod-mode configuration before any QMP work:
// it fills cfg.VMIP and cfg.QMPSocket from the live sandbox state and
// returns the resolved QEMU PID plus the sandbox identifier that owns it.
func resolveSourcePod(ctx context.Context, cfg *SourceConfig) (pid int, sandboxID string, err error) {
	addr, res, err := resolvePodSandbox(ctx, cfg.PodNamespace, cfg.PodName)
	if err != nil {
		return 0, "", err
	}
	cfg.VMIP = addr
	cfg.QMPSocket = overrideQMPSocket(cfg.QMPSocket, migcontract.DefaultQMPSocket, res.Sandbox)
	// Remove the kata-installed tc mirred ingress filter on the pod's eth0,
	// which redirects ALL ingress to tap0_kata and breaks QEMU's outbound
	// TCP migration stream. Best-effort: a pod without the filter (e.g.
	// host-network) is fine.
	netnsPath := filepath.Join("/proc", strconv.Itoa(res.PID), "ns", "net")
	if err := runCmd(ctx, "nsenter", "--net="+netnsPath, "tc", "filter", "del", "dev", "eth0", "ingress"); err != nil {
		slog.Warn("tc filter del eth0 ingress failed (probably already absent)", "error", err)
	} else {
		slog.Info("Removed kata tc mirred ingress filter on eth0", "netns", netnsPath)
	}
	return res.PID, res.Sandbox, nil
}

// RunSource initiates live migration from the source node to the destination.
//
// A deferred cleanup ensures the drive-mirror job is torn down on any early
// return, preventing resource leaks. It is disarmed on the success path.
// The IP tunnel is torn down inline after migration completes.
//
// Sequentially it:
//   - Starts a drive-mirror job to synchronize storage via NBD (unless shared-storage mode)
//   - Waits for drive-mirror to reach "ready" (full sync)
//   - Configures migration capabilities (auto-converge, multifd) and parameters
//   - Optionally measures RTT for auto-downtime calculation
//   - Starts RAM migration via QMP migrate command
//   - Polls for the STOP event (VM pause), checking for migration failures
//   - Creates an IP tunnel to forward in-flight traffic to the destination
//   - Waits for migration to complete (query-migrate polling)
//   - If migration failed, cancels it via QMP migrate-cancel
//   - Cancels the drive-mirror block job (disarms the deferred cleanup)
//   - Tears down the IP tunnel after a CNI convergence delay (immediately on failure)
func RunSource(ctx context.Context, cfg SourceConfig) error {
	out := cfg.out()
	// Stamp pod identity onto every log line for this migration so operators
	// can correlate the whole source flow in aggregated logs. One migration
	// runs per process, so mutating the default logger here is safe.
	if cfg.PodName != "" {
		slog.SetDefault(slog.Default().With("role", "source", "pod", cfg.PodName, "namespace", cfg.PodNamespace))
	}
	var resolvedQEMUPID int
	var resolvedSandboxID string
	if cfg.PodName != "" {
		pid, sandboxID, err := resolveSourcePod(ctx, &cfg)
		if err != nil {
			slog.Error("Resolve source pod failed", "pod", cfg.PodName, "namespace", cfg.PodNamespace, "error", err)
			return err
		}
		resolvedQEMUPID = pid
		resolvedSandboxID = sandboxID
	}

	// Capture the QEMU cmdline for the dest job to replay with -incoming defer.
	// Done after pod resolution (when the QEMU PID is known) and before any
	// QMP work. File-based replay paths stage this file on the dest node; the
	// Native orchestrator consumes the base64 marker emitted below. Failure is
	// fatal because replay-mode dest jobs cannot start QEMU without the cmdline.
	if cfg.EmitCmdlineTo != "" {
		if resolvedQEMUPID == 0 {
			return fmt.Errorf("no running QEMU process found in source pod %s/%s, so --emit-cmdline-to cannot resolve a PID",
				cfg.PodNamespace, cfg.PodName)
		}
		if err := captureSourceCmdline(resolvedQEMUPID, cfg.EmitCmdlineTo); err != nil {
			return fmt.Errorf("capture source QEMU cmdline: %w", err)
		}
		// The captured file is a replay-staging artifact. Its consumers (the
		// KATAMARAN_CMDLINE_B64 marker emitted below and deploy/migrate.sh's
		// kubectl cp, which copies it while this process is still running)
		// all read it mid-run. Remove it at exit so repeated migrations don't
		// accumulate stale cmdline files on the node-wide cmdline hostPath.
		defer func() {
			if rmErr := os.Remove(cfg.EmitCmdlineTo); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Warn("Failed to remove captured cmdline file", "path", cfg.EmitCmdlineTo, "error", rmErr)
			}
		}()
		// Marker line consumed by deploy/migrate.sh, printed on stdout so it
		// survives log re-formatting (slog writes to stderr in this binary).
		// Both cmdline markers are load-bearing: without them the dest only
		// discovers the gap after the guest is paused, so fail here instead.
		if err := writeMarker(out, "%s%s\n", migcontract.CmdlineAtMarker, cfg.EmitCmdlineTo); err != nil {
			return fmt.Errorf("emitting %s marker: %w", migcontract.CmdlineAtMarker, err)
		}
		// Also emit the cmdline file's contents as a single base64 line on
		// stdout. The dest binary scrapes the source pod's log via the
		// apiserver (--replay-cmdline-from-pod), avoiding a separate file
		// staging step for in-cluster orchestration.
		if cmdlineBytes, err := os.ReadFile(cfg.EmitCmdlineTo); err != nil {
			// Fail here, before any QMP work or dest sleep: the comment on
			// migcontract.CmdlineAtMarker above already establishes both markers are
			// load-bearing, and warning-then-continuing only moves the
			// failure to dest's 5-minute pod-log fetch timeout.
			return fmt.Errorf("read captured cmdline file %s for %s marker: %w", cfg.EmitCmdlineTo, migcontract.CmdlineB64Marker, err)
		} else {
			if err := writeMarker(out, "%s%s\n", migcontract.CmdlineB64Marker, base64.StdEncoding.EncodeToString(cmdlineBytes)); err != nil {
				return fmt.Errorf("emitting %s marker: %w", migcontract.CmdlineB64Marker, err)
			}
		}
		slog.Info("Captured source QEMU cmdline", "path", cfg.EmitCmdlineTo, "qemu_pid", resolvedQEMUPID)
	}

	// Emit VMConfig from the source sandbox's persist.json so the
	// dest factory can serve it to the Kata shim for VM adoption.
	// Done regardless of cmdline replay mode: any migration benefits
	// from having VMConfig available for adoption.
	if resolvedQEMUPID != 0 {
		emitVMConfig(resolvedQEMUPID, resolvedSandboxID, out)
	}

	cfg.DestIP = cfg.DestIP.Unmap()
	cfg.VMIP = cfg.VMIP.Unmap()
	if err := validateTunnelAddrs(cfg.DestIP, cfg.VMIP); err != nil {
		return err
	}
	if cfg.TunnelMode == "" {
		cfg.TunnelMode = TunnelModeIPIP
	}
	// The CLI runs the same check so a bad value exits 2 without a QMP dial.
	if err := ValidateSourceConfig(cfg); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, migrationTimeout+storageSyncTimeout)
	defer cancel()

	// In replay-cmdline mode the dest job starts AFTER us (the orchestrator
	// needs our captured cmdline to spawn dest QEMU), so the first migrate
	// connection we make would otherwise race the dest pod's startup.
	// We can't fast-fail-probe dest:4444: dest QEMU's incoming-migration
	// listener peeks for the migration magic on every connection, sees EOF
	// from a probe, and dies with "Failed to peek at channel". Instead,
	// sleep a fixed conservative window and let the QMP `migrate` command
	// be the first connection.
	if cfg.EmitCmdlineTo != "" {
		slog.Info("Waiting (sleep) for dest QEMU to come up",
			"sleep", destReplaySleep)
		timer := time.NewTimer(destReplaySleep)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return ctx.Err()
		}
	}

	migrationStart := migrationNow()

	slog.Info("Starting live migration",
		"qmp_socket", cfg.QMPSocket,
		"dest_ip", cfg.DestIP,
		"vm_ip", cfg.VMIP,
		"tunnel_mode", string(cfg.TunnelMode),
		"shared_storage", cfg.SharedStorage,
		"multifd_channels", cfg.MultifdChannels,
		"downtime_limit_ms", cfg.DowntimeLimitMS,
		"auto_downtime", cfg.AutoDowntime,
	)

	client, err := qmp.NewClient(ctx, cfg.QMPSocket)
	if err != nil {
		return fmt.Errorf("connecting to source QMP: %w", err)
	}
	defer func() {
		if err := client.Close(); err != nil {
			slog.Warn("Failed to close QMP client", "error", err)
		}
	}()

	var mirrorJobIDs []string
	downtimeLimitMS := cfg.DowntimeLimitMS
	if downtimeLimitMS <= 0 {
		// Zero is the omitted sentinel (the CLI/CRD default 25 only
		// reaches here when a caller built SourceConfig directly).
		// QEMU treats downtime-limit 0 as no bound, so an omitted value
		// would pause the guest with no cutover trigger; fall back to
		// the shared default like every other entry point.
		downtimeLimitMS = migcontract.DefaultDowntimeMS
	}

	if !cfg.SharedStorage {
		// Safety net for every early return above the explicit cancel below.
		defer func() { cancelMirrorJobs(ctx, client, mirrorJobIDs) }()

		// A rerun of RunSource on a QEMU whose first run already
		// started a mirror (the first attempt's drive-mirror response
		// was applied but lost, or the source Job restarted with
		// backoff) must reuse that job: QEMU refuses a second
		// drive-mirror on a device that already has one, and a
		// duplicate job-id is an error, so issuing drive-mirror again
		// would fail a migration that needs only to be waited on.
		// Probe query-block-jobs once up front and skip the already-
		// mirrored drives; waitForStorageSync below still validates
		// every job it waits on (present, not terminal-failed).
		existingMirrors := make(map[string]bool, len(cfg.DriveIDs))
		// The probe is advisory (a rerun skips already-mirrored drives by
		// reissuing drive-mirror), but a failed/decode-error probe must not
		// stay silent: without a log line a rerun that re-enters drive-mirror
		// on a device already mirroring, and then fails with QEMU's
		// duplicate-job error, has no trace of why the probe missed the
		// running job. Log at Warn with drive ids; fallback unchanged.
		{
			var jobs []qmp.BlockJobInfo
			if qerr := client.ExecuteInto(ctx, "query-block-jobs", nil, &jobs); qerr == nil {
				for _, job := range jobs {
					existingMirrors[job.Device] = true
				}
			} else if qmp.IsDecodeError(qerr) {
				slog.Warn("Cannot decode query-block-jobs probe for existing mirrors; will attempt drive-mirror for all drives", "drive_ids", cfg.DriveIDs, "error", qerr)
			} else {
				slog.Warn("query-block-jobs probe for existing mirrors failed; will attempt drive-mirror for all drives", "drive_ids", cfg.DriveIDs, "error", qerr)
			}
		}
		for _, driveID := range cfg.DriveIDs {
			jobID := "mirror-" + driveID
			if existingMirrors[jobID] {
				slog.Info("Reusing running storage mirror from previous attempt (drive-mirror already started)", "job_id", jobID, "drive_id", driveID)
				mirrorJobIDs = append(mirrorJobIDs, jobID)
				continue
			}
			targetNBD := fmt.Sprintf("nbd:%s:%s:exportname=%s", formatQEMUHost(cfg.DestIP), nbdPort, driveID)
			slog.Info("Initiating storage mirror (drive-mirror)", "target", targetNBD, "drive_id", driveID)
			if _, err = client.Execute(ctx, "drive-mirror", qmp.DriveMirrorArgs{
				Device: driveID,
				Target: targetNBD,
				Sync:   qmp.DriveMirrorSyncFull,
				Mode:   qmp.DriveMirrorModeExisting,
				JobID:  jobID,
			}); err != nil {
				slog.Error("Drive-mirror failed", "target", targetNBD, "drive_id", driveID, "error", err)
				return fmt.Errorf("starting drive-mirror for %s: %w", driveID, err)
			}
			mirrorJobIDs = append(mirrorJobIDs, jobID)
		}

		slog.Info("Waiting for storage mirrors to synchronize", "drives", len(mirrorJobIDs))
		storageSyncStart := migrationNow()
		if err = waitForStorageSync(ctx, client, mirrorJobIDs...); err != nil {
			return fmt.Errorf("storage sync failed after %s: %w", migrationNow().Sub(storageSyncStart).Round(time.Millisecond), err)
		}
		slog.Info("All storage mirrors synchronized", "drives", len(mirrorJobIDs), "duration_ms", logging.DurationMS(migrationNow().Sub(storageSyncStart)))
	} else {
		slog.Info("Shared storage mode: skipping drive-mirror")
	}

	slog.Info("Configuring RAM migration")
	// Always enable auto-converge: if the guest's dirty page rate exceeds the
	// transfer rate, QEMU will throttle guest vCPUs to ensure migration converges.
	// Without this, migration could run indefinitely on write-heavy workloads.
	caps := migrationCapabilities(cfg.MultifdChannels)
	if cfg.MultifdChannels > 0 {
		slog.Info("Multifd enabled", "channels", cfg.MultifdChannels)
	}
	if _, err = client.Execute(ctx, "migrate-set-capabilities", qmp.MigrateSetCapabilitiesArgs{
		Capabilities: caps,
	}); err != nil {
		return fmt.Errorf("setting migration capabilities: %w", err)
	}

	var rttMS int64
	downtimeFromRTT := false
	if cfg.AutoDowntime {
		floorMS := cfg.AutoDowntimeFloorMS
		if floorMS <= 0 {
			floorMS = rttMinOverheadMS
		}
		rtt, err := measureRTTFunc(cfg.DestIP)
		if err != nil {
			slog.Warn("Failed to measure RTT for auto-downtime, using fallback", "error", err, "fallback_ms", downtimeLimitMS)
		} else {
			// Round up like autoDowntimeMS does for the 2x budget: truncating
			// a sub-millisecond RTT to rtt_ms=0 while applied_ms includes its
			// 1ms contribution misstates the measured RTT by a whole unit on
			// the marker operators pivot on. Negative (clock step) clamps to 0.
			rttMS = logging.DurationMSCeil(rtt)
			calculatedDowntime, clamped := autoDowntimeMS(rtt, floorMS)
			if clamped {
				slog.Warn("Auto-calculated downtime limit capped",
					"downtime_ms", calculatedDowntime, "rtt_ms", rttMS, "floor_ms", floorMS,
					"cap_ms", migcontract.MaxDowntimeMS)
			}
			slog.Info("Auto-calculated downtime limit", "downtime_ms", calculatedDowntime, "rtt_ms", rttMS, "floor_ms", floorMS)
			downtimeLimitMS = calculatedDowntime
			downtimeFromRTT = true
		}
	}
	// Stable, parser-friendly marker: surfaces the downtime limit the
	// source actually programmed into QEMU (post auto-calc, post fallback)
	// so the orchestrator can stamp it on the StatusUpdate / Migration CR
	// before the cutover even starts. auto=true means the applied value
	// came from the RTT calculation; on RTT failure the --downtime
	// fallback is programmed and auto stays false so consumers don't
	// mistake spec.downtimeMS for an auto-derived limit.
	if err := writeMarker(out, "%s applied_ms=%d rtt_ms=%d auto=%t\n",
		migcontract.DowntimeLimitMarker, downtimeLimitMS, rttMS, downtimeFromRTT); err != nil {
		slog.Warn("Failed to emit downtime limit marker; orchestrator will not stamp spec.downtimeMS", "error", err)
	}

	if _, err = client.Execute(ctx, "migrate-set-parameters", qmp.MigrateSetParametersArgs{
		DowntimeLimit:   int64(downtimeLimitMS),
		MaxBandwidth:    maxBandwidth,
		MultifdChannels: int64(cfg.MultifdChannels),
	}); err != nil {
		return fmt.Errorf("setting migration parameters: %w", err)
	}

	// A rerun of RunSource on a QEMU whose first run already issued
	// migrate (the first attempt's migrate response was applied but
	// lost, or the source Job restarted with backoff) must reuse that
	// transfer: QEMU rejects a second migrate while one is active, and
	// a completed transfer cannot be re-driven, so issuing migrate
	// again would fail a migration that needs only to be waited on.
	// Probe query-migrate once up front — the RAM-migration analogue of
	// the query-block-jobs probe above — and skip the migrate command
	// when a transfer is already active or completed; waitForVMStop /
	// waitForMigrationComplete below then converge on the running
	// transfer. A failed/decode-error probe must not stay silent (a
	// rerun that re-enters migrate and then fails with QEMU's
	// duplicate-migration error would have no trace of why the probe
	// missed), so log at Warn; fallback is to issue migrate as before.
	// Only active-family and completed statuses count as "already
	// migrating": none (fresh QEMU), cancelled, and failed are all
	// re-drivable, so a rerun after a failed/cancelled attempt still
	// issues migrate exactly once.
	alreadyMigrating := false
	if probe, qerr := queryMigrateInfo(ctx, client); qerr == nil {
		switch probe.Status {
		case qmp.MigrateStatusSetup, qmp.MigrateStatusActive,
			qmp.MigrateStatusPreSwitchover, qmp.MigrateStatusDeviceAndContention,
			qmp.MigrateStatusPostSwitchover, qmp.MigrateStatusPaused,
			qmp.MigrateStatusCancelling, qmp.MigrateStatusCompleted:
			alreadyMigrating = true
			slog.Info("Reusing running RAM migration from previous attempt (migrate already started)", "status", probe.Status)
		}
	} else {
		slog.Warn("query-migrate probe for existing migration failed; will attempt migrate", "error", qerr)
	}

	uri := fmt.Sprintf("tcp:%s:%s", formatQEMUHost(cfg.DestIP), ramMigrationPort)
	if alreadyMigrating {
		slog.Info("RAM migration already in progress from previous attempt. Waiting for VM to pause (STOP event)")
	} else if _, err = client.Execute(ctx, "migrate", qmp.MigrateArgs{URI: uri}); err != nil {
		return fmt.Errorf("starting RAM migration to %s: %w", uri, err)
	} else {
		slog.Info("RAM migration started. Waiting for VM to pause (STOP event)")
	}

	// From here until waitForMigrationComplete settles the outcome, the RAM
	// migration is an external job running inside the source QEMU. Every
	// early return in between (STOP-wait failure, tunnel name/setup failure)
	// must cancel it, or the abandoned migration keeps streaming toward the
	// destination and holds the guest paused after this process gave up.
	// Disarmed once the completion path has owned the outcome; it issues its
	// own migrate-cancel when waitForMigrationComplete reports a failure.
	migrationActive := true
	defer func() {
		if !migrationActive {
			return
		}
		cctx, ccancel := cleanupCtx(ctx)
		defer ccancel()
		if _, cancelErr := client.Execute(cctx, "migrate-cancel", nil); cancelErr != nil {
			slog.Warn("Failed to cancel abandoned migration", "error", cancelErr)
		} else {
			slog.Info("Abandoned migration cancelled via QMP")
		}
	}()

	if err = waitForVMStop(ctx, client); err != nil {
		return err
	}

	slog.Info("VM paused. Redirecting in-flight packets to destination")

	tunnelCreated := false
	var tunnelName string
	if cfg.TunnelMode == TunnelModeNone {
		slog.Info("Tunnel mode 'none': skipping IP tunnel setup")
	} else if name, genErr := generateTunnelNameWith(cfg.TunnelNameSource); genErr != nil {
		return fmt.Errorf("generating tunnel name: %w", genErr)
	} else if err := setupTunnel(ctx, cfg.DestIP, cfg.VMIP, cfg.TunnelMode, name); err != nil {
		return fmt.Errorf("failed to create IP tunnel: %w", err)
	} else {
		tunnelName = name
		tunnelCreated = true
		slog.Info("IP tunnel established. Traffic redirected", "tunnel", tunnelName)
	}
	// Stable, parser-friendly phase marker: the VM is paused and in-flight
	// traffic is now buffered/redirected, so the downtime window is open. The
	// orchestrator scrapes this from the pod log and surfaces it as the
	// PhaseCutover status update.
	if err := writeMarker(out, "%sphase=cutover\n", migcontract.PhaseMarker); err != nil {
		slog.Warn("Failed to emit cutover marker; orchestrator will not surface PhaseCutover", "error", err)
	}
	slog.Info("Waiting for migration to complete")

	info, migrationErr := waitForMigrationComplete(ctx, client, out)

	if migrationErr == nil && info.Status == qmp.MigrateStatusCompleted {
		slog.Info("Migration completed", "actual_downtime_ms", info.Downtime, "total_time_ms", info.TotalTime, "setup_time_ms", info.SetupTime, "ram_transferred", info.RAM.Transferred, "ram_total", info.RAM.Total)
		if err := writeMarker(out, "%sdowntime_ms=%d total_time_ms=%d ram_transferred=%d ram_total=%d\n",
			migcontract.ResultMarker, info.Downtime, info.TotalTime, info.RAM.Transferred, info.RAM.Total); err != nil {
			slog.Warn("Failed to emit result marker; orchestrator will not record the migration result", "error", err)
		}
	}

	if migrationErr != nil {
		cctx, ccancel := cleanupCtx(ctx)
		defer ccancel()
		if _, cancelErr := client.Execute(cctx, "migrate-cancel", nil); cancelErr != nil {
			slog.Warn("Failed to cancel migration", "error", cancelErr)
		} else {
			slog.Info("Migration cancelled via QMP")
		}
	}
	migrationActive = false

	if !cfg.SharedStorage {
		cancelMirrorJobs(ctx, client, mirrorJobIDs)
		mirrorJobIDs = nil
		slog.Info("Storage mirrors cancelled")
	}

	if tunnelCreated {
		if migrationErr == nil {
			delay := cfg.CNIConvergenceDelay
			if delay <= 0 {
				delay = postMigrationTunnelDelay
			}
			slog.Info("Waiting for CNI convergence", "delay", delay)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
			case <-timer.C:
			}
		}
		cctx, ccancel := cleanupCtx(ctx)
		defer ccancel()
		teardownTunnel(cctx, tunnelName)
	}

	if migrationErr != nil {
		slog.Error("Migration failed", "error", migrationErr, "duration_ms", logging.DurationMS(migrationNow().Sub(migrationStart)))
		return migrationErr
	}

	slog.Info("Source cleanup complete. Migration succeeded", "duration_ms", logging.DurationMS(migrationNow().Sub(migrationStart)))
	return nil
}

var measureRTTFunc = measureRTT

// measureRTT estimates network round-trip time to the destination by sending
// ICMP echo requests, used for auto-downtime calculation. Returns the best
// (lowest) of three successful samples; any failed sample aborts the
// measurement so callers can fall back explicitly.
//
// We previously TCP-probed dest:4444 but that's the same port the destination
// QEMU's migrate-incoming listener accepts on: every probe consumed a
// connection and poisoned the listener, surfacing as "Failed to peek at
// channel" once the real migration handshake arrived. ICMP is non-disruptive.
func measureRTT(destIP netip.Addr) (time.Duration, error) {
	const samples = 3
	// maxUnrelatedReplies bounds how many foreign ICMP packets we tolerate
	// across the whole measurement before bailing. Without a cap the retry
	// loop (i--) can spin forever on a busy network where most replies do
	// not match our id+seq.
	const maxUnrelatedReplies = samples * 5
	// replyBufferSize is the largest ICMP packet a read can return: the
	// 1500-byte IPv4 MTU, enough for any echo reply we send.
	const replyBufferSize = 1500
	network := "ip4:icmp"
	listenAddr := "0.0.0.0"
	var icmpType icmp.Type = ipv4.ICMPTypeEcho
	if destIP.Is6() {
		network = "ip6:ipv6-icmp"
		listenAddr = "::"
		icmpType = ipv6.ICMPTypeEchoRequest
	}
	conn, err := icmp.ListenPacket(network, listenAddr)
	if err != nil {
		return 0, fmt.Errorf("opening ICMP socket (does the pod have CAP_NET_RAW?): %w", err)
	}
	defer func() { _ = conn.Close() }()

	dst := &net.IPAddr{IP: net.IP(destIP.AsSlice())}
	id := os.Getpid() & 0xffff
	// Overall settle bound, anchored at the first send. Each sample's read
	// gets rttDialTimeout, but the unrelated-reply retry (i--) re-arms that
	// deadline, and a stream of foreign packets arriving just inside every
	// window could otherwise keep this measurement alive far longer than
	// the source's startup budget justifies. The bound spans samples *
	// rttDialTimeout of legitimate retry headroom; crossing it fails the
	// measurement so the caller falls back explicitly, like any failed
	// sample.
	settleStart := migrationNow()
	settleBudget := time.Duration(samples) * rttDialTimeout * 2
	var best time.Duration
	bestSet := false // i-- retries below can revisit i==0 after a success, so track "first sample" explicitly
	unrelated := 0
	for i := 0; i < samples; i++ {
		msg := icmp.Message{
			Type: icmpType,
			Code: 0,
			Body: &icmp.Echo{
				ID:   id,
				Seq:  i + 1,
				Data: []byte("katamaran-rtt"),
			},
		}
		buf, err := msg.Marshal(nil)
		if err != nil {
			return 0, fmt.Errorf("marshalling ICMP echo %d/%d: %w", i+1, samples, err)
		}
		start := migrationNow()
		if _, err := conn.WriteTo(buf, dst); err != nil {
			return 0, fmt.Errorf("RTT sample %d/%d send failed: %w", i+1, samples, err)
		}
		// Elapsed budget via Sub on migrationNow readings (monotonic in
		// production): After() on wall instants would extend past the bound
		// on a backward NTP step and expire it instantly on a forward step.
		elapsed := migrationNow().Sub(settleStart)
		if elapsed > settleBudget {
			return 0, fmt.Errorf("RTT measurement abandoned after %s of unrelated replies/slow path", settleBudget)
		}
		readDeadline := migrationNow().Add(rttDialTimeout)
		if remaining := settleBudget - elapsed; rttDialTimeout > remaining {
			readDeadline = migrationNow().Add(remaining)
		}
		if err := conn.SetReadDeadline(readDeadline); err != nil {
			return 0, fmt.Errorf("RTT sample %d/%d set deadline: %w", i+1, samples, err)
		}
		reply := make([]byte, replyBufferSize)
		n, _, err := conn.ReadFrom(reply)
		if err != nil {
			return 0, fmt.Errorf("RTT sample %d/%d recv failed: %w", i+1, samples, err)
		}
		rtt := migrationNow().Sub(start)
		// Sanity-check the reply: ignore unrelated ICMP traffic and require an
		// echo-reply matching our id+seq before counting the sample.
		proto := 1 // ICMPv4
		if destIP.Is6() {
			proto = 58 // ICMPv6
		}
		parsed, perr := icmp.ParseMessage(proto, reply[:n])
		if perr != nil {
			return 0, fmt.Errorf("RTT sample %d/%d parse failed: %w", i+1, samples, perr)
		}
		echo, ok := parsed.Body.(*icmp.Echo)
		if !ok || echo.ID != id || echo.Seq != i+1 {
			unrelated++
			if unrelated > maxUnrelatedReplies {
				return 0, fmt.Errorf("RTT measurement abandoned after %d unrelated ICMP replies", unrelated)
			}
			i-- // not our reply, retry this sample
			continue
		}
		slog.Debug("RTT sample", "sample", i+1, "of", samples, "rtt", rtt)
		// A negative sample (backward clock step between send/recv stamps)
		// would win the minimum and erase the other two samples' budget:
		// autoDowntimeMS then grants the floor as if the path were free.
		// Treat it as zero, like autoDowntimeMS's own guard.
		if rtt < 0 {
			rtt = 0
		}
		if !bestSet || rtt < best {
			best = rtt
			bestSet = true
		}
	}

	slog.Info("RTT measurement complete", "best", best, "samples", samples)
	return best, nil
}

// logTransientQueryError logs at Debug for the first few consecutive
// query-migrate failures and escalates to Warn per logging.TransientLevel,
// so a flapping QMP socket surfaces in production logs without spamming on
// every transient timeout.
func logTransientQueryError(ctx context.Context, msg string, err error, consecutive int) {
	slog.Log(ctx, logging.TransientLevel(consecutive), msg, "error", err, "consecutive_errors", consecutive)
}

// migrationProgressChanged reports whether an updated query-migrate sample
// crosses a log threshold compared to the previously logged sample: the
// migration status changed, or the remaining byte count halved. Shared by
// the STOP-event poller and the completion poller so their throttling
// behavior cannot drift.
func migrationProgressChanged(lastStatus qmp.MigrateStatus, lastRemaining int64, info qmp.MigrateInfo) bool {
	return info.Status != lastStatus ||
		(lastRemaining > 0 && info.RAM.Remaining <= lastRemaining/2)
}

// autoDowntimeMS derives the auto-calculated downtime limit from the measured
// round-trip time and the caller's floor, rounding the RTT budget up to the
// next whole millisecond so a sub-millisecond RTT still contributes a unit.
// The sum is capped at migcontract.MaxDowntimeMS: floorMS alone is validated against that
// cap at every entry point, but the RTT budget is added on top here, and
// QEMU holds the guest stopped for up to downtime-limit after pre-copy, so an
// uncapped total would stall a VM for minutes on a converging migration.
// Reports whether the cap was applied.
func autoDowntimeMS(rtt time.Duration, floorMS int) (downtimeMS int, clamped bool) {
	// A negative RTT (clock step between send and receive stamps) must not
	// subtract from the floor: rtt*2 of -1.5ms is -3ms, giving a downtime
	// below the validated floor. Treat it as zero, leaving the floor.
	// Likewise saturate before multiplying: an RTT past MaxDuration/2 wraps
	// negative in int64 nanoseconds and silently grants the floor minimum.
	if rtt < 0 {
		rtt = 0
	}
	if rtt > time.Duration(math.MaxInt64/rttMultiplier) {
		return migcontract.MaxDowntimeMS, true
	}
	budget := rtt * rttMultiplier
	budgetMS := budget.Milliseconds()
	if budget%time.Millisecond != 0 {
		budgetMS++
	}
	total := budgetMS + int64(floorMS)
	if total < 0 {
		total = 0
	}
	if total > migcontract.MaxDowntimeMS {
		return migcontract.MaxDowntimeMS, true
	}
	return int(total), false
}

// ramProgressPct returns the transferred share of total RAM in percent,
// guarded against a non-positive Total (a zero total is the normal
// pre-migration state where QMP reports absent RAM as 0; negative is a
// malformed decode and would flip the sign) and clamped to [0,100]: QEMU
// can report Transferred > Total while the last pages settle, and a log
// line reading 150% or -50% breaks the same contract transferPercent enforces.
func ramProgressPct(info qmp.MigrateInfo) float64 {
	if info.RAM.Total <= 0 {
		return 0
	}
	return clampPct(float64(info.RAM.Transferred) / float64(info.RAM.Total) * 100)
}

// clampPct folds a raw transferred/total percentage into [0,100]. QEMU can
// report Offset/Transferred past Len/Total (or negative) while finalizing;
// an unclamped value would log past 100% and poison caller thresholds.
func clampPct(pct float64) float64 {
	// NaN fails both comparisons below and would pass through to the log
	// line and the caller's threshold arithmetic (pct-lastLoggedPct >= 5
	// stays false forever, suppressing every later progress log). Fold it
	// to 0 with the other out-of-range values.
	if math.IsNaN(pct) || pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// migrationTerminalError checks if a migration status indicates a terminal
// state. Returns (true, nil) for completed, (true, err) for failed/cancelled,
// and (false, nil) for in-progress states.
func migrationTerminalError(status qmp.MigrateStatus, errorDesc string) (bool, error) {
	switch status {
	case qmp.MigrateStatusCompleted:
		return true, nil
	case qmp.MigrateStatusFailed:
		if errorDesc != "" {
			return true, fmt.Errorf("%w: %s", errMigrationFailed, errorDesc)
		}
		return true, errMigrationFailed
	case qmp.MigrateStatusCancelled:
		return true, errMigrationCancelled
	}
	return false, nil
}

// cancelMirrorJobs force-cancels every drive-mirror block job. Best-effort:
// each failure is logged and the remaining jobs are still cancelled, since a
// leftover block job keeps the source QEMU from releasing the device. The
// calls run on a cleanup context so the cancel still works after the
// migration context is cancelled.
func cancelMirrorJobs(ctx context.Context, client *qmp.Client, jobIDs []string) {
	if len(jobIDs) == 0 {
		return
	}
	cctx, ccancel := cleanupCtx(ctx)
	defer ccancel()
	for _, jid := range jobIDs {
		if _, err := client.Execute(cctx, "block-job-cancel", qmp.BlockJobCancelArgs{
			Device: jid,
			Force:  true,
		}); err != nil {
			slog.Warn("Failed to cancel block job", "job_id", jid, "error", err)
		}
	}
}

// waitForStorageSync polls query-block-jobs until ALL drive-mirror jobs reach
// the "ready" state, indicating full synchronization. Fails if any job
// disappears, never appears within jobAppearTimeout, or reaches a terminal
// failure state.
func waitForStorageSync(ctx context.Context, client *qmp.Client, jobIDs ...string) error {
	ctx, cancel := context.WithTimeout(ctx, storageSyncTimeout)
	defer cancel()

	type jobState struct {
		seen          bool
		ready         bool
		lastLoggedPct float64
		lastOffset    int64
		lastLogTime   time.Time
	}
	state := make(map[string]*jobState, len(jobIDs))
	for _, id := range jobIDs {
		state[id] = &jobState{lastLoggedPct: -1}
	}
	// Elapsed-time budget, measured with Sub on monotonic readings:
	// comparing a wall-clock After(start.Add(timeout)) would compare
	// wall-clock readings (After ignores the monotonic clock), so a
	// backward NTP step would hang the wait past its budget and a
	// forward step would abort a healthy sync early.
	appearStart := migrationNow()
	syncStart := migrationNow()
	ticker := time.NewTicker(storagePollInterval)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return fmt.Errorf("storage sync: %w", ctx.Err())
		}

		var jobs []qmp.BlockJobInfo
		if err := client.ExecuteInto(ctx, "query-block-jobs", nil, &jobs); err != nil {
			if qmp.IsDecodeError(err) {
				slog.Error("Storage sync aborted: cannot decode query-block-jobs response",
					"job_ids", jobIDs, "duration_ms", logging.DurationMS(migrationNow().Sub(syncStart)), "error", err)
				return fmt.Errorf("unmarshaling block jobs: %w", err)
			}
			if ctx.Err() != nil {
				return fmt.Errorf("storage sync: %w", ctx.Err())
			}
			// A single failed read aborts a sync that has been running for
			// minutes to hours. Name the drives it was waiting on, or the
			// log cannot say what the aborted sync was doing.
			slog.Error("Storage sync aborted: query-block-jobs failed",
				"job_ids", jobIDs, "duration_ms", logging.DurationMS(migrationNow().Sub(syncStart)), "error", err)
			return fmt.Errorf("querying block jobs: %w", err)
		}
		jobsByID := make(map[string]*qmp.BlockJobInfo, len(jobs))
		for i := range jobs {
			jobsByID[jobs[i].Device] = &jobs[i]
		}

		allReady := true
		for _, jobID := range jobIDs {
			js := state[jobID]
			job := jobsByID[jobID]
			if job == nil {
				if js.seen {
					return fmt.Errorf("block mirror job %q disappeared", jobID)
				}
				if migrationNow().Sub(appearStart) > jobAppearTimeout {
					return fmt.Errorf("block mirror job %q did not appear", jobID)
				}
				allReady = false
				continue
			}
			js.seen = true
			// Terminal-failed: IsTerminal covers concluded/null (with
			// auto-finalize/dismiss defaults a ready mirror concludes
			// only via cancel, which this loop never issues, so a
			// concluded job here is a failure) plus pending/aborting/
			// undefined, which can never become ready. A non-empty
			// QMP error field means the job did not complete
			// successfully even if its status still reads running.
			if job.Status.IsTerminal() || job.Error != "" {
				if job.Error != "" {
					return fmt.Errorf("block mirror job %q failed (status=%s): %s", jobID, job.Status, job.Error)
				}
				return fmt.Errorf("block mirror job %q failed (status=%s)", jobID, job.Status)
			}
			if job.Ready {
				if !js.ready {
					slog.Info("Storage mirror ready", "job_id", jobID)
				}
				js.ready = true
				continue
			}
			js.ready = false
			allReady = false
			if job.Len > 0 {
				// Clamp like ramProgressPct: QMP can report Offset > Len
				// (job finalizing), and an unclamped pct would log past 100%
				// and poison lastLoggedPct so the next sample never reaches
				// the +5 threshold again. A negative Offset likewise.
				pct := clampPct(float64(job.Offset) / float64(job.Len) * 100)
				if pct-js.lastLoggedPct >= 5 || js.lastLoggedPct < 0 {
					attrs := []any{"job_id", jobID, "progress_pct", pct, "offset", job.Offset, "len", job.Len}
					if !js.lastLogTime.IsZero() && job.Offset > js.lastOffset {
						dt := migrationNow().Sub(js.lastLogTime).Seconds()
						if dt > 0 {
							mbps := float64(job.Offset-js.lastOffset) / dt / (1024 * 1024)
							attrs = append(attrs, "throughput_mibps", mbps)
						}
					}
					slog.Info("Storage sync progress", attrs...)
					js.lastLoggedPct = pct
					js.lastOffset = job.Offset
					js.lastLogTime = migrationNow()
				}
			}
		}
		if allReady {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("storage sync: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// queryMigrateTimeout caps each individual query-migrate call. Far below
// the global executeTimeout so a stalled QMP socket (typical post-handover
// behavior on the source side as kata-shim cleans up the source QEMU)
// fails fast and the polling loop's retry/grace logic takes over.
const queryMigrateTimeout = 5 * time.Second

// postActiveStallGrace is how long waitForMigrationComplete tolerates
// consecutive query-migrate failures before declaring success. The dest
// side has the authoritative completion signal (RESUME event); on the
// source side the QMP socket frequently goes silent once kata-shim
// notices the source QEMU has handed over and starts tearing it down.
// Treating that stall as success matches the orchestrator's dual-poll
// outcome matrix. var (not const) so tests can shrink it without
// 30s waits.
var postActiveStallGrace = 30 * time.Second

// waitForVMStop blocks until the guest pauses, which is when the downtime
// window opens. It polls migration status sequentially in the same loop as
// the STOP wait rather than using a separate goroutine for each: the QMP
// socket is not concurrency-safe, and a single loop is what detects a
// migration that failed without ever emitting STOP.
//
// The loop runs until ctx ends, so the caller's Job deadline is the bound.
func waitForVMStop(ctx context.Context, client *qmp.Client) error {
	var lastLoggedStatus qmp.MigrateStatus
	var lastLoggedRemaining int64
	var queryErrors int
	for {
		err := client.WaitForEvent(ctx, "STOP", migrationPollInterval)
		if err == nil {
			return nil // VM stopped.
		}
		// A desynchronized stream never recovers on its own, so retrying
		// would burn the whole migration budget against a dead connection.
		if errors.Is(err, qmp.ErrDesynced) {
			return fmt.Errorf("waiting for STOP: %w", err)
		}

		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			return fmt.Errorf("unexpected error waiting for STOP event: %w", err)
		}

		// The wait timed out: check whether the background migration failed.
		info, qerr := queryMigrateInfo(ctx, client)
		if qerr != nil {
			queryErrors++
			logTransientQueryError(ctx, "Transient query-migrate error during STOP polling", qerr, queryErrors)
			continue
		}
		queryErrors = 0
		// Log only on status change or significant progress (remaining bytes halved).
		if migrationProgressChanged(lastLoggedStatus, lastLoggedRemaining, info) {
			slog.Info("Migration progress", "status", info.Status, "progress_pct", ramProgressPct(info), "ram_transferred", info.RAM.Transferred, "ram_total", info.RAM.Total, "ram_remaining", info.RAM.Remaining)
			lastLoggedStatus = info.Status
			lastLoggedRemaining = info.RAM.Remaining
		}
		terminal, termErr := migrationTerminalError(info.Status, info.ErrorDesc)
		if !terminal {
			continue
		}
		if termErr != nil {
			return fmt.Errorf("during STOP polling: %w", termErr)
		}
		slog.Warn("Migration completed without explicit STOP event", "status", info.Status)
		return nil
	}
}

// waitForMigrationComplete polls query-migrate until migration reaches a
// terminal state (completed, failed, or cancelled). Times out after
// migrationTimeout.
//
// Each poll uses a per-call queryMigrateTimeout, so a stalled QMP socket
// fails this short call rather than hanging the whole polling loop on the
// global executeTimeout (2 min). Sustained QMP failures are interpreted
// as a successful handover (kata-shim tearing down source QEMU
// post-completion). The caller invokes this only after the VM is
// paused and the tunnel cutover is complete, so a QMP failure
// here is a hand-off signal, not an early-stage error.
func waitForMigrationComplete(ctx context.Context, client *qmp.Client, out io.Writer) (qmp.MigrateInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, migrationTimeout)
	defer cancel()

	ticker := time.NewTicker(migrationPollInterval)
	defer ticker.Stop()

	var prevStatus qmp.MigrateStatus
	var lastLoggedRemaining int64
	var firstStallAt time.Time

	for {
		if ctx.Err() != nil {
			slog.Warn("Migration timed out during completion wait", "last_status", prevStatus)
			return qmp.MigrateInfo{}, fmt.Errorf("migration: %w", ctx.Err())
		}

		queryCtx, queryCancel := context.WithTimeout(ctx, queryMigrateTimeout)
		info, err := queryMigrateInfo(queryCtx, client)
		queryCancel()
		if err != nil {
			if errors.Is(err, errQueryDecode) {
				// The socket answered with garbage: a protocol fault, not a
				// handover stall. Fail loudly instead of waiting out the grace
				// window on a broken connection.
				return qmp.MigrateInfo{}, fmt.Errorf("unmarshaling migration status: %w", err)
			}
			if ctx.Err() != nil {
				slog.Warn("Migration timed out during completion wait", "last_status", prevStatus)
				return qmp.MigrateInfo{}, fmt.Errorf("migration: %w", ctx.Err())
			}
			// Per-call timeout or transient QMP error. Treat as
			// kata-shim tearing down source QEMU after handover; the
			// dest side has the authoritative RESUME signal.
			if firstStallAt.IsZero() {
				firstStallAt = migrationNow()
			}
			if migrationNow().Sub(firstStallAt) > postActiveStallGrace {
				slog.Info("Source QMP stalled past grace window; assuming completed (kata-shim teardown)",
					"last_status", prevStatus, "stall", migrationNow().Sub(firstStallAt).Round(time.Millisecond))
				return qmp.MigrateInfo{}, nil
			}
			slog.Warn("query-migrate stalled (will retry; assume completed if grace exceeded)",
				"error", err, "last_status", prevStatus, "stall", migrationNow().Sub(firstStallAt).Round(time.Millisecond))
		} else {
			firstStallAt = time.Time{} // reset on any successful query
			if migrationProgressChanged(prevStatus, lastLoggedRemaining, info) {
				slog.Info("Migration status", "status", info.Status, "ram_transferred", info.RAM.Transferred, "ram_total", info.RAM.Total, "ram_remaining", info.RAM.Remaining)
				// Stable, parser-friendly progress marker the orchestrator
				// scrapes from pod logs to surface RAM transfer progress
				// without depending on slog's text/json layout.
				if err := writeMarker(out, "%sstatus=%s ram_transferred=%d ram_total=%d ram_remaining=%d\n",
					migcontract.ProgressMarker, info.Status, info.RAM.Transferred, info.RAM.Total, info.RAM.Remaining); err != nil {
					slog.Warn("Failed to emit progress marker; orchestrator will not see RAM transfer progress", "error", err)
				}
				prevStatus = info.Status
				lastLoggedRemaining = info.RAM.Remaining
			}
			if terminal, termErr := migrationTerminalError(info.Status, info.ErrorDesc); terminal {
				return info, termErr
			}
		}
		select {
		case <-ctx.Done():
			return qmp.MigrateInfo{}, fmt.Errorf("migration: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// writeMarker emits one parser-friendly marker line on out and reports write
// failures. The marker channel is the sole way the orchestrator and the dest
// binary learn what the source did, so a lost write is a silent failure unless
// the caller acts on it.
func writeMarker(out io.Writer, format string, args ...any) error {
	if _, err := fmt.Fprintf(out, format, args...); err != nil {
		return fmt.Errorf("writing migration marker: %w", err)
	}
	return nil
}

// emitVMConfig reads the source sandbox's persist.json and emits the
// VMConfig as a base64-encoded stdout marker. The dest binary scrapes
// this from the source pod's log to populate migration-meta.json so the
// factory can serve it to the Kata shim for VM adoption.
//
// sandboxID, when non-empty, names the sandbox that resolvePodSandbox already
// matched to qemuPID, so its persist.json is read directly. Only when that
// hint is absent or does not hold the running QEMU does this fall back to
// scanning every sandbox, which is O(sandboxes) reads and full JSON parses of
// multi-KB persist.json files.
func emitVMConfig(qemuPID int, sandboxID string, out io.Writer) {
	if sandboxID != "" {
		persistPath := filepath.Join(sandboxpersist.Root, sandboxID, "persist.json")
		if raw, err := sandboxpersist.ReadPersist(persistPath); err == nil {
			if emitVMConfigFrom(raw, qemuPID, sandboxID, out) {
				return
			}
		} else if !os.IsNotExist(err) {
			slog.Warn("emitVMConfig: read resolved sandbox persist.json failed; falling back to scan",
				"path", persistPath, "error", err)
		}
	}
	emitVMConfigByScan(qemuPID, out)
}

// emitVMConfigFrom emits the markers when raw is a persist.json whose
// HypervisorState names qemuPID. Reports whether it emitted; a non-match is
// not an error, it just means the caller's hint was wrong.
func emitVMConfigFrom(raw []byte, qemuPID int, sandboxID string, out io.Writer) bool {
	var persist struct {
		HypervisorState struct {
			Pid int `json:"Pid"`
		} `json:"HypervisorState"`
		Config sandboxpersist.KataPersistConfig `json:"Config"`
	}
	if err := json.Unmarshal(raw, &persist); err != nil {
		slog.Warn("Failed to parse Kata persist.json for VMConfig emission", "sandbox", sandboxID, "error", err)
		return false
	}
	if persist.HypervisorState.Pid != qemuPID {
		return false
	}
	vmCfg, err := sandboxpersist.MarshalVMConfig(persist.Config.HypervisorType, persist.Config.HypervisorConfig, persist.Config.KataAgentConfig)
	if err != nil {
		// The PID matched but the config is unusable. Emitting markers
		// carrying an empty/garbage payload would decode downstream as a
		// present-but-broken VMConfig; emit nothing (the dest then falls
		// back to cold start, loudly in its own logs) and report emitted
		// so the scan stops at the VM that actually owns this PID.
		slog.Warn("Cannot build VMConfig from Kata persist.json; emitting no VMConfig markers, factory adoption will fall back to cold start", "sandbox", sandboxID, "error", err)
		return true
	}
	if _, err := fmt.Fprintf(out, "%s%s\n", migcontract.VMConfigB64Marker, base64.StdEncoding.EncodeToString(vmCfg)); err != nil {
		slog.Warn("Failed to write VMConfig marker", "sandbox", sandboxID, "error", err)
		return true
	}
	if _, err := fmt.Fprintf(out, "%s%s\n", migcontract.AgentConfigB64Marker, base64.StdEncoding.EncodeToString(persist.Config.KataAgentConfig)); err != nil {
		slog.Warn("Failed to write AgentConfig marker", "sandbox", sandboxID, "error", err)
		return true
	}
	slog.Info("Emitted VMConfig for factory adoption", "sandbox", sandboxID, "size", len(vmCfg))
	return true
}

// emitVMConfigByScan locates the sandbox owning qemuPID by reading every
// sandbox's persist.json under sandboxpersist.Root. Used when the caller's sandbox
// hint is missing or stale.
func emitVMConfigByScan(qemuPID int, out io.Writer) {
	entries, err := os.ReadDir(sandboxpersist.Root)
	if err != nil {
		slog.Warn("Cannot read sandbox dir for VMConfig emission; factory VM adoption will fall back to cold start", "dir", sandboxpersist.Root, "error", err)
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		persistPath := filepath.Join(sandboxpersist.Root, e.Name(), "persist.json")
		raw, err := sandboxpersist.ReadPersist(persistPath)
		if err != nil {
			if !os.IsNotExist(err) {
				slog.Warn("emitVMConfig: read sandbox persist.json failed", "path", persistPath, "error", err)
			}
			continue
		}
		if emitVMConfigFrom(raw, qemuPID, e.Name(), out) {
			return
		}
	}
	slog.Info("No matching sandbox found for VMConfig emission", "qemu_pid", qemuPID)
}
