// Package factory implements a gRPC CacheService server that serves
// migrated QEMU VM state to Kata Containers' VM cache protocol.
//
// After a live migration completes, the destination katamaran process
// writes a migration-meta.json file next to the QMP socket. The
// factory's directory watcher picks it up and offers it to the server
// via OfferVM. The Kata shim then connects over the Unix socket, calls
// GetBaseVM, and adopts the already-running VM instead of cold-booting
// a new one.
package factory

import (
	"bytes"
	"context"
	"errors"
	"expvar"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maci0/katamaran/internal/factory/cachepb"
	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/migrationmeta"
	"golang.org/x/text/unicode/norm"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// maxQueuedVMs caps the pending-VM queue length. With vm_cache disabled
// (the current daemonset default) nothing calls GetBaseVM, so an unbounded
// queue would accumulate one entry per successful migration for the life
// of this long-lived node daemon. Dropping the oldest offer is safe: a
// fresh migration-meta.json is far more likely to correspond to a still-
// running surviving QEMU than an old one.
const maxQueuedVMs = 8

// queuedVMTTL bounds how long an offered VM stays adoptable. The watcher
// already prunes its seen-set when a sandbox dir disappears, but the queue
// itself never expired entries: with vm_cache disabled nothing pops the
// queue, and a stale offer (dead QEMU pid, reused pid) would be handed to
// the next adopting shim indefinitely. 5 min matches the dest Job's
// adoption window (the reconciler waits 5s for the factory, then creates
// the adoption pod) with generous headroom for slow nodes, while bounding
// staleness for a queue that is never drained.
const queuedVMTTL = 5 * time.Minute

// queuedVM pairs an offered state with the moment it was offered so
// GetBaseVM/Status can drop expired entries instead of serving a VM
// whose QEMU may no longer exist.
type queuedVM struct {
	state   MigrationState
	offered time.Time
	// sourcePath is the migration-meta.json path the watcher offered
	// this entry from (empty for direct OfferVM callers). The queue is
	// keyed for invalidation by that path: when the watcher sees the
	// path gone or republished with different bytes, the queued entry
	// is retracted rather than served until its TTL. Without this a
	// sandbox dir removed mid-window left a dead-QEMU offer adoptable
	// for up to queuedVMTTL, and a republish under a new ID left the
	// superseded offer ahead of its replacement in FIFO order.
	sourcePath string
}

// expiryLocked drops queue entries older than queuedVMTTL and returns the
// dropped entries for logging. Caller holds s.mu. A re-offer of the same ID
// refreshes `offered` (and replaces state), so only genuinely stale
// entries expire; FIFO order is otherwise preserved.
func (s *Server) expiryLocked(now time.Time) []MigrationState {
	var dropped []MigrationState
	keep := s.queue[:0]
	for _, q := range s.queue {
		if now.Sub(q.offered) > queuedVMTTL {
			dropped = append(dropped, q.state)
			continue
		}
		keep = append(keep, q)
	}
	// Zero the tail so dropped entries' strings are not retained.
	for i := len(keep); i < len(s.queue); i++ {
		s.queue[i] = queuedVM{}
	}
	s.queue = keep
	return dropped
}

// Process-wide factory counters. The factory has no metrics HTTP endpoint
// (it is a node-local gRPC daemon on a Unix socket), so the shutdown log
// line is the only scrape: main() reads these counters at exit and emits
// them, so offered vs. served vs. dropped vs. empty-queue fallbacks and
// watch-scan failures survive process death alongside the logs. A factory
// that offers many VMs but serves few is silently cold-creating every
// sandbox; a factory whose scan-error counter advances is blind to
// migrations on this node.
//
// factoryErrorsTotal is the log-alertable aggregate: the per-cause
// counters above reach an operator only as a periodic/shutdown log line,
// which no alert can fire on, so a blind watcher (scan errors every poll)
// paged nobody until a human read the node logs. Every other counter's
// Add site mirrors here, so one PrometheusRule alert on this series
// (monitoring.yaml, emitted via the factory's periodic counters line as
// factory_errors_total) covers scan errors, scan panics, queue-full and
// TTL-expiry drops, and recovered handler/poller panics (RecordPanic) —
// the failure modes, not the healthy offered/served flow.
var (
	// factoryErrorsTotal mirrors fScanErrors+fScanPanics+fDropped+fExpired+fPanics: see
	// the block comment above.
	factoryErrorsTotal = expvar.NewInt("katamaran_factory_errors_total")
	fOffered           = expvar.NewInt("katamaran_factory_vm_offered_total")
	fServed            = expvar.NewInt("katamaran_factory_vm_served_total")
	fDropped           = expvar.NewInt("katamaran_factory_vm_dropped_total")
	// fExpired counts queue entries dropped by TTL expiry in logExpired.
	// Those Warn lines existed but counted nothing, so the periodic line
	// could not distinguish "queue never drains (vm_cache off)" from
	// "offers expire before any shim adopts" and the alert never fired.
	fExpired      = expvar.NewInt("katamaran_factory_vm_expired_total")
	fEmptyQueue   = expvar.NewInt("katamaran_factory_vm_empty_queue_total")
	fConfigMisses = expvar.NewInt("katamaran_factory_vmconfig_unavailable_total")
	fScanErrors   = expvar.NewInt("katamaran_factory_watch_scan_errors_total")
	fScanPanics   = expvar.NewInt("katamaran_factory_watch_scan_panics_total")
	// fPanics counts recovered panics outside the watcher scan (the gRPC
	// handler interceptor in cmd/katamaran-factory and the VMConfig poller
	// in nodeconfig.go). Those sites logged at Error but counted nothing, so
	// the periodic counters line and the factory_errors_total alert could
	// not see a handler panicking on every call while the watcher stayed
	// healthy. RecordPanic is the one Add site (see below).
	fPanics = expvar.NewInt("katamaran_factory_panics_total")
)

// RecordPanic counts one recovered panic outside the watcher scan and
// mirrors it into factoryErrorsTotal, so cmd/katamaran-factory's gRPC
// interceptor and the VMConfig poller feed the same log-based alert as
// watcher scan errors. Exported because the interceptor lives in cmd.
func RecordPanic() {
	fPanics.Add(1)
	factoryErrorsTotal.Add(1)
}

// CountersSnapshot returns the live factory counters for the periodic
// counters line and the shutdown log line (see cmd/katamaran-factory).
// The daemon has no metrics endpoint, so these values reaching the log
// is what lets an operator correlate offered/served/dropped/fallbacks and
// scan/handler failures with the watcher logs. panics counts RecordPanic
// recoveries outside the watcher scan (handler interceptor, VMConfig
// poller); scanPanics is the watcher-only subset.
func CountersSnapshot() (offered, served, dropped, expired, emptyQueue, configMisses, scanErrors, scanPanics, panics, errors int64) {
	return fOffered.Value(), fServed.Value(), fDropped.Value(), fExpired.Value(),
		fEmptyQueue.Value(), fConfigMisses.Value(), fScanErrors.Value(), fScanPanics.Value(), fPanics.Value(), factoryErrorsTotal.Value()
}

// MigrationState is the metadata written by the destination katamaran
// process after a successful incoming live migration (migration-meta.json
// next to the QMP socket). It is the reader-side name for
// migrationmeta.MigrationMeta, the single definition of that file's format;
// the factory translates it into the GrpcVM proto that Kata's shim expects.
type MigrationState = migrationmeta.MigrationMeta

// Server implements cachepb.CacheServiceServer, serving migrated VMs
// to Kata shims that connect over the factory's Unix socket.
type Server struct {
	cachepb.UnimplementedCacheServiceServer

	mu                        sync.Mutex
	queue                     []queuedVM
	quit                      chan struct{}
	quitOnce                  sync.Once
	vmConfig                  []byte // JSON-serialized VMConfig for Config() RPC
	agentConfig               []byte // JSON-serialized AgentConfig for Config() RPC
	vmConfigUnavailableLogged bool
	// emptyQueueLogged is the one-shot guard for the empty-queue Warn
	// (same shape as vmConfigUnavailableLogged): with vm_cache_number=1
	// every fresh sandbox calls GetBaseVM, so a per-call Warn buries the
	// adoption-miss signal this line exists for. Reset on the next offer.
	emptyQueueLogged bool

	// clock stamps offered entries and drives queuedVMTTL expiry in
	// OfferVM/GetBaseVM/Status. Production uses time.Now (see NewServer);
	// a replay substitutes a scripted reading so the same offer/expire/
	// serve script decides expiry identically instead of sleeping out
	// the TTL or depending on real elapsed time. Same seam shape as
	// dashboard.App.clock. Nil means time.Now (zero-value Servers keep
	// working).
	clock func() time.Time

	// pidSource supplies the factory PID Status reports to the shim.
	// Production is os.Getpid (see NewServer); a replay substitutes a
	// fixed PID so a scripted Status reply replays byte-identically
	// instead of leaking the host process identity into the reply.
	// Nil means os.Getpid (zero-value Servers keep working).
	pidSource func() int64

	// dequeueAttempts counts entries into the locked section of GetBaseVM.
	// Tests use it to cancel a caller after it has passed the pre-lock
	// context check and is blocked on s.mu; it is not part of the protocol.
	dequeueAttempts atomic.Int64
}

// NewServer returns a Server ready to accept OfferVM calls and serve
// gRPC requests from Kata shims.
func NewServer() *Server {
	return &Server{
		quit:      make(chan struct{}),
		clock:     time.Now,
		pidSource: func() int64 { return int64(os.Getpid()) },
	}
}

// pidOrReal returns the factory PID Status reports (os.Getpid unless a
// replay script substituted pidSource). See the pidSource field.
func (s *Server) pidOrReal() int64 {
	if s.pidSource != nil {
		return s.pidSource()
	}
	return int64(os.Getpid())
}

// clockOrReal returns the Server clock reading (time.Now unless a replay
// substitutes a scripted clock). See the clock field.
func (s *Server) clockOrReal() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// OfferVM enqueues a migrated VM so the next GetBaseVM caller can
// adopt it. Called by the directory watcher when a new
// migration-meta.json appears. The queue is capped at maxQueuedVMs;
// when full, the oldest offer is dropped (same pattern as the QMP
// client's bounded event buffer).
//
// A migration re-offered under the same ID (retry after a failed
// GetBaseVM handoff, or the source re-running its offer) replaces its
// queued entry in place instead of queueing a second copy: GetBaseVM
// pops FIFO with no identity check, so a duplicate would let a stale
// entry (dead QEMU pid, older hypervisor state) be handed out for the
// same migration after the newer one was served.
func (s *Server) OfferVM(state MigrationState) { s.offerVM(state, "") }

// OfferVMFrom is OfferVM tagged with the meta path the watcher offered
// from, so RetractVM (by path) can invalidate the entry when that path
// is republished or disappears.
func (s *Server) OfferVMFrom(state MigrationState, sourcePath string) {
	s.offerVM(state, sourcePath)
}

// sameVMID reports whether two migration IDs name the same queued VM
// under NFC equality. The watcher already keys seen/current on the
// NFC-normalized directory, but the meta file ID field is authored
// independently by the dest writer (sandbox basename) and can arrive
// NFD while a re-offer arrives NFC: byte equality would queue the
// same VM twice for two shims to adopt. Mirrors the watcher's
// metaSeenKey policy and orchestrator.SameNode.
func sameVMID(a, b string) bool {
	return a != "" && norm.NFC.String(a) == norm.NFC.String(b)
}

func (s *Server) offerVM(state MigrationState, sourcePath string) {
	droppedID := ""
	droppedMigrationID := ""
	s.mu.Lock()
	now := s.clockOrReal()
	dropped := s.expiryLocked(now)
	// A re-offer of a VM already queued (watcher rescan after a lost
	// stat, or a reused sandbox path republished with new content) is
	// not a second VM: one migrated QEMU can be adopted once. Replace
	// its queued entry in place instead of queueing a second copy that
	// would hand the same VM to two shims; an identical re-offer
	// replaces with the same content.
	if state.ID != "" {
		for i := range s.queue {
			if sameVMID(s.queue[i].state.ID, state.ID) {
				// Keep the path tag: a re-offer from the same path (or an
				// untagged retry of a tagged entry) must stay retractable
				// by that path.
				path := sourcePath
				if path == "" {
					path = s.queue[i].sourcePath
				}
				s.queue[i] = queuedVM{state: state, offered: now, sourcePath: path}
				depth := len(s.queue)
				s.emptyQueueLogged = false
				s.mu.Unlock()
				s.logExpired(dropped)
				fOffered.Add(1)
				slog.Info("VM offered to factory", "sandbox_id", state.ID, "migration_id", state.MigrationID, "qemu_pid", state.QEMUPid, "queue_depth", depth)
				return
			}
		}
	}
	if len(s.queue) >= maxQueuedVMs {
		// Zero the dropped slot before re-slicing so its ID string is not
		// retained by the underlying array.
		droppedID = s.queue[0].state.ID
		droppedMigrationID = s.queue[0].state.MigrationID
		s.queue[0] = queuedVM{}
		s.queue = s.queue[1:]
	}
	s.queue = append(s.queue, queuedVM{state: state, offered: now, sourcePath: sourcePath})
	depth := len(s.queue)
	s.emptyQueueLogged = false
	s.mu.Unlock()
	s.logExpired(dropped)
	// Logging happens after unlocking: slog writes to stderr, and a slow
	// log consumer must not stall the watcher or gRPC handlers behind s.mu.
	fOffered.Add(1)
	if droppedID != "" {
		fDropped.Add(1)
		factoryErrorsTotal.Add(1)
		slog.Warn("Factory VM queue full, dropping oldest offer",
			"dropped_sandbox_id", droppedID, "dropped_migration_id", droppedMigrationID, "incoming_sandbox_id", state.ID, "incoming_migration_id", state.MigrationID, "queued", depth)
	}
	slog.Info("VM offered to factory", "sandbox_id", state.ID, "migration_id", state.MigrationID, "qemu_pid", state.QEMUPid, "queue_depth", depth)
}

// RetractVM drops queued entries matching the given identity and
// returns the dropped IDs. With both byID and byPath set both must
// match (the entry this path offered under that ID); with only one
// set, that one decides. It is the watcher's
// invalidation path: a meta path that disappears, or is republished
// with new bytes, supersedes whatever was offered from it, so the old
// offer must not be served (dead QEMU pid, reused pid) merely because
// its TTL has not elapsed. Entries offered without a path tag are
// retractable only by ID.
func (s *Server) RetractVM(byID, byPath string) []string {
	if byID == "" && byPath == "" {
		return nil
	}
	// Path identity is NFC, mirroring watcher.metaSeenKey: an entry
	// offered from the NFD spelling of a sandbox dir must retract when
	// the same dir is republished/removed under its NFC twin (and vice
	// versa), or the stale offer stays adoptable ahead of its
	// replacement. The stored sourcePath stays verbatim for the
	// filesystem; only the comparison normalizes. ASCII paths are
	// already NFC, so the common case is unchanged.
	nfcPath := norm.NFC.String(byPath)
	s.mu.Lock()
	var dropped []MigrationState
	keep := s.queue[:0]
	for _, q := range s.queue {
		match := (byPath != "" && norm.NFC.String(q.sourcePath) == nfcPath && (byID == "" || sameVMID(q.state.ID, byID))) ||
			(byPath == "" && byID != "" && sameVMID(q.state.ID, byID))
		if match {
			dropped = append(dropped, q.state)
			continue
		}
		keep = append(keep, q)
	}
	for i := len(keep); i < len(s.queue); i++ {
		s.queue[i] = queuedVM{}
	}
	s.queue = keep
	s.mu.Unlock()
	ids := make([]string, len(dropped))
	for i, st := range dropped {
		ids[i] = st.ID
		slog.Warn("Factory VM queue entry retracted (meta source gone or superseded)", "sandbox_id", st.ID, "migration_id", st.MigrationID)
	}
	return ids
}

// logExpired reports queue entries dropped by expiryLocked. Called
// without s.mu held so a slow log consumer cannot stall handlers.
func (s *Server) logExpired(dropped []MigrationState) {
	for _, st := range dropped {
		fExpired.Add(1)
		factoryErrorsTotal.Add(1)
		slog.Warn("Factory VM queue entry expired before adoption", "sandbox_id", st.ID, "migration_id", st.MigrationID, "ttl_ms", logging.DurationMS(queuedVMTTL))
	}
}

// Config returns the stored VMConfig + AgentConfig from the most recent
// migration-meta.json. Returns Unavailable until SetConfig has been called,
// so the shim falls back to direct VM creation in that window. After Quit
// it returns Unavailable ("shutting down"), like GetBaseVM, so a caller
// cannot adopt a VM from a factory that is going away. A canceled or
// expired caller context is reported with the matching Canceled /
// DeadlineExceeded code, like GetBaseVM, instead of a fabricated
// Unavailable config miss.
func (s *Server) Config(ctx context.Context, _ *emptypb.Empty) (*cachepb.GrpcVMConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, ctxErrStatus(err)
	}
	select {
	case <-s.quit:
		return nil, status.Error(codes.Unavailable, "factory shutting down")
	default:
	}
	s.mu.Lock()
	// Recheck under the lock, mirroring GetBaseVM: a context that expired
	// while this call waited for s.mu must not be counted (or logged) as a
	// config miss.
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, ctxErrStatus(err)
	}
	if len(s.vmConfig) > 0 {
		vmConfig := bytes.Clone(s.vmConfig)
		agentConfig := bytes.Clone(s.agentConfig)
		s.mu.Unlock()
		return &cachepb.GrpcVMConfig{
			Data:        vmConfig,
			AgentConfig: agentConfig,
		}, nil
	}
	queueDepth := len(s.queue)
	shouldLog := !s.vmConfigUnavailableLogged
	s.vmConfigUnavailableLogged = true
	s.mu.Unlock()
	fConfigMisses.Add(1)
	if shouldLog {
		slog.Warn("Factory VMConfig unavailable; Config RPC callers will fall back to cold VM creation", "queue_depth", queueDepth)
	}
	return nil, status.Errorf(codes.Unavailable, "VMConfig not yet available")
}

// SetConfig sets the VMConfig and AgentConfig returned by Config().
// Called at startup with the Kata sandbox persist.json contents and again
// by the directory watcher whenever a fresh migration-meta.json carries
// VMConfig from the source pod.
func (s *Server) SetConfig(vmConfig, agentConfig []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vmConfig = bytes.Clone(vmConfig)
	s.agentConfig = bytes.Clone(agentConfig)
	s.vmConfigUnavailableLogged = false
}

// GetBaseVM serves the next queued migration state, or returns Unavailable
// when the queue is empty so the kata-shim falls back to cold VM creation.
//
// Why not block: with vm_cache_number=1 in Kata's config, kata-shim calls
// GetBaseVM for EVERY new sandbox, not just adoption pods. Blocking here
// would stall every fresh pod creation until either a migration occurs or
// the shim's CheckRequest deadline trips, breaking the cluster for normal
// workloads.
//
// Race vs. adoption: the reconciler writes migration-meta.json on the
// dest node BEFORE creating the adoption pod, and waits 5s before the
// pod create call. The watcher's 2s poll picks the meta file up and
// calls OfferVM in that window, so by the time the adoption pod's
// kata-shim hits GetBaseVM, the queue is populated.
func (s *Server) GetBaseVM(ctx context.Context, _ *emptypb.Empty) (*cachepb.GrpcVM, error) {
	if err := ctx.Err(); err != nil {
		return nil, ctxErrStatus(err)
	}
	s.dequeueAttempts.Add(1)
	s.mu.Lock()
	select {
	case <-s.quit:
		s.mu.Unlock()
		return nil, status.Error(codes.Unavailable, "factory shutting down")
	default:
	}
	// Recheck under the lock: the pre-lock check above misses a context that
	// expired while this call waited for s.mu, and popping the queue for a
	// caller that will never see the VM drops a migrated state permanently.
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, ctxErrStatus(err)
	}
	dropped := s.expiryLocked(s.clockOrReal())
	if len(s.queue) == 0 {
		shouldLog := !s.emptyQueueLogged
		s.emptyQueueLogged = true
		s.mu.Unlock()
		s.logExpired(dropped)
		fEmptyQueue.Add(1)
		// First empty serve since the last offer logs at Warn: kata-shim
		// cold-creates silently, so without this line an adoption that
		// missed the queue (watcher lag, expired offer) is
		// indistinguishable from a healthy no-migration request. Later
		// empties are counted (fEmptyQueue, periodic counters line) but
		// not logged: with vm_cache_number=1 every sandbox calls here,
		// and a per-call Warn would bury real signal. One Warn per
		// offer-epoch preserves the pivot without the noise.
		if shouldLog {
			slog.Warn("Factory VM queue empty; shim will cold-create", "queue_depth", 0)
		}
		return nil, status.Error(codes.Unavailable, "no migrated VM available; shim should cold-create")
	}
	s.emptyQueueLogged = false
	state := s.queue[0].state
	s.queue[0] = queuedVM{}
	s.queue = s.queue[1:]
	s.mu.Unlock()
	s.logExpired(dropped)

	fServed.Add(1)
	slog.Info("Serving VM to shim", "sandbox_id", state.ID, "migration_id", state.MigrationID, "qemu_pid", state.QEMUPid)
	return &cachepb.GrpcVM{
		Id:         state.ID,
		Hypervisor: state.HypervisorState,
		ProxyPid:   state.VirtiofsdPid,
		Cpu:        state.CPU,
		Memory:     state.Memory,
	}, nil
}

// ctxErrStatus maps a caller-context error to its gRPC status code:
// DeadlineExceeded for an expired deadline, Canceled otherwise. Shared by
// every RPC so a dead caller never reads as a server-side Unavailable.
func ctxErrStatus(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(codes.DeadlineExceeded, err.Error())
	}
	return status.Error(codes.Canceled, err.Error())
}

// Status returns the number of VMs currently queued and the server's PID.
// After Quit it returns Unavailable, matching GetBaseVM/Config, instead of
// reporting a live-looking queue for a factory that is shutting down. A
// canceled or expired caller context is reported with the matching
// Canceled / DeadlineExceeded code, like GetBaseVM.
func (s *Server) Status(ctx context.Context, _ *emptypb.Empty) (*cachepb.GrpcStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, ctxErrStatus(err)
	}
	select {
	case <-s.quit:
		return nil, status.Error(codes.Unavailable, "factory shutting down")
	default:
	}
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, ctxErrStatus(err)
	}
	dropped := s.expiryLocked(s.clockOrReal())
	n := len(s.queue)
	vms := make([]*cachepb.GrpcVMStatus, n)
	for i, q := range s.queue {
		st := q.state
		vms[i] = &cachepb.GrpcVMStatus{
			Pid:    st.QEMUPid,
			Cpu:    st.CPU,
			Memory: st.Memory,
		}
	}
	s.mu.Unlock()
	s.logExpired(dropped)
	return &cachepb.GrpcStatus{
		Pid:      s.pidOrReal(),
		Vmstatus: vms,
	}, nil
}

// Quit signals the server to shut down gracefully. Subsequent Config,
// GetBaseVM, and Status calls return Unavailable on the closed quit channel.
// A canceled or expired caller context is reported with the matching
// Canceled / DeadlineExceeded code and does not quit the server, like
// every sibling RPC: a caller that is already gone must not shut the
// factory down as a side effect it will never learn about.
func (s *Server) Quit(ctx context.Context, _ *emptypb.Empty) (*emptypb.Empty, error) {
	if err := ctx.Err(); err != nil {
		return nil, ctxErrStatus(err)
	}
	s.quitOnce.Do(func() {
		slog.Info("Quit requested via gRPC")
		close(s.quit)
	})
	return &emptypb.Empty{}, nil
}

// QuitCh returns a channel that is closed when Quit is called.
// The main entrypoint uses this to trigger a graceful shutdown.
func (s *Server) QuitCh() <-chan struct{} {
	return s.quit
}
