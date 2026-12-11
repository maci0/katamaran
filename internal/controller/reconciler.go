// Package controller implements a minimal Kubernetes controller for the
// Migration CRD (katamaran.io/v1alpha1). It uses the dynamic client +
// a polling reconcile loop to keep the dependency footprint small (no
// controller-runtime, no codegen).
//
// Lifecycle:
//
//  1. Reconciler periodically lists Migration resources cluster-wide.
//  2. For each new Migration (no .status.phase), translate .spec into
//     orchestrator.Request, call orchestrator.Apply, update .status with
//     the assigned migrationID. A goroutine consumes Watch events and
//     patches .status.phase on each update.
//  3. For each Migration in a non-terminal phase that the controller is
//     not currently tracking (e.g. after a controller restart), poll the
//     underlying source/dest Jobs directly to determine the outcome and
//     patch .status.phase accordingly.
//  4. For each Migration with a DeletionTimestamp set, call
//     orchestrator.Stop on its tracked migrationID, then remove the
//     finalizer so kube-apiserver can finish deleting the CR.
//
// This is the operator-grade equivalent of the dashboard's POST
// /api/migrate flow. Both consume the same orchestrator.Request type so
// behavioural drift between UI submissions and CRD-driven submissions is
// impossible.
package controller

import (
	"context"
	"encoding/json"
	"expvar"
	"fmt"
	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/migcontract"
	"log/slog"
	"maps"
	"math"
	"runtime/debug"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/maci0/katamaran/internal/adopt"
	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/orchestrator"
)

// Process-wide expvar counters surfaced by katamaran-mgr's /metrics
// (Prometheus text-format) endpoint, and by /debug/vars (JSON) when the
// process was started with --enable-debug. Plain expvar (no Prometheus
// client dep) keeps the mgr image small; the /metrics handler walks the
// expvar registry in-process.
var (
	mDispatched        = expvar.NewInt("katamaran_migrations_dispatched_total")
	mSucceeded         = expvar.NewInt("katamaran_migrations_succeeded_total")
	mFailed            = expvar.NewInt("katamaran_migrations_failed_total")
	mRecovered         = expvar.NewInt("katamaran_migrations_recovered_total")
	mResumed           = expvar.NewInt("katamaran_migrations_resumed_total")
	mDeleted           = expvar.NewInt("katamaran_migrations_deleted_total")
	mInflight          = expvar.NewInt("katamaran_migrations_inflight")
	mReconcileErrors   = expvar.NewInt("katamaran_migrations_reconcile_errors_total")
	mStatusPatchErrs   = expvar.NewInt("katamaran_migrations_status_patch_errors_total")
	mTerminalPatchLost = expvar.NewInt("katamaran_migrations_terminal_status_patch_exhausted_total")
	mWatchLost         = expvar.NewInt("katamaran_migrations_watch_lost_total")
	mWorkerPanics      = expvar.NewInt("katamaran_migrations_worker_panics_total")
	// Duration sum + histogram-style buckets by outcome, mirroring the
	// dashboard's migration duration series so both entry points answer
	// "how long did migrations take, and did they succeed" the same way.
	// outcome is fixed ("success"/"error"), never a migration ID, so the
	// series stay bounded.
	mDurationMS       = expvar.NewInt("katamaran_migrations_duration_ms_total")
	mDurationBuckets  = expvar.NewMap("katamaran_migrations_duration_ms_buckets")
	mResultsByOutcome = expvar.NewMap("katamaran_migrations_results_by_outcome")
	// Worker saturation: reconcileAll skips a Migration when all slots
	// are taken (tryAcquireWorker refused). Without a counter that skip
	// is silent — no log, no metric — so a saturated pool (32
	// migrations in flight) delays new Migrations invisibly. The gauge
	// tracks live slots; the counter tracks each refusal, so rate()
	// over the counter answers "how long was the pool full".
	mWorkerBusy           = expvar.NewInt("katamaran_migrations_worker_busy")
	mWorkerSaturatedTotal = expvar.NewInt("katamaran_migrations_worker_saturated_total")
)

// migrationProgress tracks per-migration progress for Prometheus export.
// Keyed by migration ID. Entries are added on dispatch and removed when
// the dispatch or recover goroutine exits. The /metrics handler iterates
// this map via MigrationProgressSnapshot and emits labeled gauges.
var migrationProgress sync.Map // map[string]MigrationProgressEntry

// migrationProgressMu serialises updateProgressMetrics' load-modify-store
// sequence. sync.Map makes each Load/Store individually safe, but the RMW
// as a whole is not: two dispatch/recover goroutines for the same ID could
// interleave Load/Store and let the second Store resurrect a stale entry,
// clobbering the first update's non-zero fields (high-water semantics).
// Which interleavings can pair two writers on one ID? Two CRs bound to the
// same orchestrator ID via joinInFlight, or a metrics scrape racing a
// dispatch goroutine still draining a shared updates channel. The lock is
// held only for the map RMW (no I/O, no callbacks), so it cannot invert
// Reconciler.mu (never taken here) or block the /metrics Range for long.
var migrationProgressMu sync.Mutex

// migrationProgressDone tombstones ids whose dispatch/recover goroutine
// has exited (guarded by migrationProgressMu). A late update after that
// goroutine's Delete would otherwise resurrect the entry with no deleter.
// Bounded: cleared wholesale past maxProgressTombstones; a cleared id is
// dead beyond any in-flight update (channel drained before exit), and
// orchestrator ids are never reused, so no live migration is affected.
var migrationProgressDone = map[string]struct{}{}

const maxProgressTombstones = 4096

// MigrationProgressEntry holds per-migration metrics for Prometheus export.
type MigrationProgressEntry struct {
	Phase             string
	RAMTransferred    int64
	RAMTotal          int64
	DowntimeMS        int64
	AppliedDowntimeMS int64
	RTTMS             int64
}

func updateProgressMetrics(u orchestrator.StatusUpdate) {
	id := string(u.ID)
	if id == "" {
		return
	}
	migrationProgressMu.Lock()
	defer migrationProgressMu.Unlock()
	var e MigrationProgressEntry
	if v, ok := migrationProgress.Load(id); ok {
		// Checked assertion: only updateProgressMetrics stores here, but a
		// future writer storing another type must not panic the dispatcher.
		e, _ = v.(MigrationProgressEntry)
	} else if _, done := migrationProgressDone[id]; done {
		// A dispatch/recover goroutine already exited and deleted this
		// id (its defer releases the same mutex, so the Delete and this
		// check cannot interleave). A late update racing that exit —
		// e.g. drained from the shared updates channel — would
		// otherwise Store a fresh entry with no owner left to delete
		// it, pinning a stale /metrics series for the process life.
		// IDs are never reused (crypto-rand orchestrator ids), so a
		// tombstone can never block a legit later migration. Bounded
		// by the same workers cap as live entries: tombstones are
		// pruned when the count would exceed it (see below).
		return
	}
	e.Phase = string(u.Phase)
	if u.RAMTransferred > 0 {
		e.RAMTransferred = u.RAMTransferred
	}
	if u.RAMTotal > 0 {
		e.RAMTotal = u.RAMTotal
	}
	if u.DowntimeMS > 0 {
		e.DowntimeMS = u.DowntimeMS
	}
	if u.AppliedDowntimeMS > 0 {
		e.AppliedDowntimeMS = u.AppliedDowntimeMS
	}
	if u.RTTMS > 0 {
		e.RTTMS = u.RTTMS
	}
	migrationProgress.Store(id, e)
}

// deleteMigrationProgress removes a finished migration's entry and
// tombstones its id so a late update cannot resurrect it (see
// migrationProgressDone). Takes migrationProgressMu so the
// Delete+tombstone are atomic against updateProgressMetrics' RMW.
func deleteMigrationProgress(id string) {
	if id == "" {
		return
	}
	migrationProgressMu.Lock()
	migrationProgress.Delete(id)
	if len(migrationProgressDone) >= maxProgressTombstones {
		clear(migrationProgressDone)
	}
	migrationProgressDone[id] = struct{}{}
	migrationProgressMu.Unlock()
}

// MigrationProgressSnapshot returns a point-in-time copy of all tracked
// migration progress entries, for use by the /metrics handler.
func MigrationProgressSnapshot() map[string]MigrationProgressEntry {
	out := make(map[string]MigrationProgressEntry)
	migrationProgress.Range(func(k, v any) bool {
		key, kok := k.(string)
		entry, vok := v.(MigrationProgressEntry)
		if kok && vok {
			out[key] = entry
		}
		return true
	})
	return out
}

// recordMigrationOutcome records a terminal migration outcome: the
// duration sum/buckets and the per-outcome counter. outcome is
// "success" or "error" only.
func recordMigrationOutcome(d time.Duration, outcome string) {
	recordMigrationDuration(d)
	mResultsByOutcome.Add(outcome, 1)
}

// recordMigrationDuration records only the duration sum/buckets. Paths that
// already count the outcome elsewhere (patchStatusTerminal on the
// watch-lost branch) must not double-count it via recordMigrationOutcome.
func recordMigrationDuration(d time.Duration) {
	// Negative d (clock step) must not subtract from the monotonic ms sum.
	if d < 0 {
		d = 0
	}
	mDurationMS.Add(d.Milliseconds())
	mDurationBuckets.Add(migcontract.MigrationDurationBucket(d), 1)
}

// MigrationGVR is the GroupVersionResource the controller reconciles.
var MigrationGVR = schema.GroupVersionResource{
	Group:    "katamaran.io",
	Version:  "v1alpha1",
	Resource: "migrations",
}

// finalizerName guards against deletion of a Migration CR while the
// underlying Jobs are still running. Reconcile removes it after
// orchestrator.Stop has been called on the tracked migrationID.
const finalizerName = "katamaran.io/finalizer"

// Reconciler watches Migration resources and submits each pending one to
// the embedded orchestrator. Status is patched back to the CR as the
// orchestrator emits StatusUpdate events.
type Reconciler struct {
	Dynamic       dynamic.Interface
	Kube          kubernetes.Interface // optional; enables restart recovery via direct Job inspection
	Orchestrator  orchestrator.Orchestrator
	Discoverer    orchestrator.Discoverer // resolves source node + dest IP from the spec
	PollInterval  time.Duration
	StatusTimeout time.Duration
	AllowedImage  string

	// AdoptionCreatorUser is the apiserver-authenticated username
	// allowed to create adoption pods through the webhook bypass
	// (see DefaultAdoptionCreatorUser). Empty means the shipped
	// katamaran-mgr ServiceAccount.
	AdoptionCreatorUser string

	mu       sync.Mutex
	tracking map[types.NamespacedName]*track // migrations currently being watched
	// terminalClaimed records keys whose terminal outcome counters this
	// process has already applied, keyed
	// by Migration CR with its migrationID. Recovery and dispatch can both
	// reach the terminal transition for the same CR (restart between the
	// terminal patch and untrack, stale list before the patch lands);
	// the status patch itself is idempotent, but counting the outcome and
	// running sourceCleanup/adoption twice is not. Bounded by pruning on
	// every reconcileAll pass to keys still present in the cluster (see
	// pruneFinalizerErrors); a CR deleted here also drops its entry.
	terminalClaimed map[types.NamespacedName]string
	// outcomeClaimed is the same exactly-once claim for post-success side
	// effects (handleMigrationOutcome): kept separate from
	// terminalClaimed because recovery claims the terminal counters
	// (patchStatusTerminal) immediately before running those effects, and
	// dispatch counts success itself without patchStatusTerminal.
	outcomeClaimed map[types.NamespacedName]string

	// workers bounds concurrent dispatch/recover goroutines. Each holds
	// Job watches and pollers for up to StatusTimeout, so one goroutine
	// per Migration CR with no cap lets a burst of CRs (or a restart
	// recovering many) accumulate unbounded goroutines and apiserver
	// watches. When full, reconcileAll skips the CR this tick and the
	// next poll retries it; no CR is dropped and no tracking entry is
	// claimed for work that never started.
	workers chan struct{}

	pending *pendingAdoptionRegistry // ReplicaSet UIDs in source-deleted-adoption-pending window; consulted by webhook

	// now is the wall clock every status stamp and elapsed-duration metric
	// in dispatch runs on. It defaults to time.Now; a replayed dispatch
	// script substitutes a scripted clock so coalescing decisions and
	// persisted startedAt/completedAt are byte-identical across replays
	// instead of depending on how long the scheduler stalled between
	// updates. Same seam as pending.now and orchestrator's native.ids.
	now func() time.Time

	// finalizerErrs counts consecutive addFinalizer failures per Migration.
	// Entries are pruned every pass (see reconcileAll), so it stays bounded by
	// the number of Migrations lacking our finalizer.
	finalizerErrs map[types.NamespacedName]int
}

// track holds the per-migration state the controller needs to handle
// CR deletion: the cancel func for the dispatch/recover goroutine.
//
// maxConcurrentMigrations caps simultaneous dispatch/recover goroutines.
// Migrations beyond the cap stay untracked and are picked up by a later
// poll once a slot frees, so the cap delays rather than drops work.
const maxConcurrentMigrations = 32

// clock returns the reconciler's wall clock, tolerating zero-value
// Reconcilers built as struct literals (tests, ShouldDenyPodCreate-only
// webhook receivers) that never passed through NewReconciler.
func (r *Reconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

type track struct {
	cancel context.CancelFunc
}

// NewReconciler builds a reconciler with sensible defaults.
func NewReconciler(dyn dynamic.Interface, kube kubernetes.Interface, orch orchestrator.Orchestrator, disc orchestrator.Discoverer) *Reconciler {
	return &Reconciler{
		Dynamic:      dyn,
		Kube:         kube,
		Orchestrator: orch,
		Discoverer:   disc,
		PollInterval: 5 * time.Second,
		// Must outlive every budget the migration Jobs themselves allow,
		// or the watch dies mid-transfer and a healthy migration gets
		// marked Failed. Shares its value with the rendered Jobs'
		// activeDeadlineSeconds (migcontract.JobActiveDeadline) so the
		// two budgets cannot drift apart.
		StatusTimeout: migcontract.JobActiveDeadline,
		tracking:      map[types.NamespacedName]*track{},
		workers:       make(chan struct{}, maxConcurrentMigrations),
		pending:       newPendingAdoptionRegistry(),
		now:           time.Now,
		finalizerErrs: map[types.NamespacedName]int{},
	}
}

// Run blocks until ctx is cancelled. It periodically polls the Migration
// resources and dispatches new ones to the orchestrator.
func (r *Reconciler) Run(ctx context.Context) error {
	ticker := time.NewTicker(r.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			r.tickOnce(ctx)
		}
	}
}

// tickOnce runs a single reconcileAll pass with panic recovery. A panic in
// the reconcile loop would otherwise kill the goroutine and the controller
// would silently stop reconciling without any liveness signal change.
func (r *Reconciler) tickOnce(ctx context.Context) {
	defer func() {
		if rec := recover(); rec != nil {
			mWorkerPanics.Add(1)
			slog.Error("reconcile tick panic", "panic", rec, "stack", string(debug.Stack()))
		}
	}()
	if err := r.reconcileAll(ctx); err != nil {
		mReconcileErrors.Add(1)
		slog.Error("reconcile loop failed", "error", err)
	}
}

const (
	reconcilePageSize int64 = 500
	// recoverPageSize bounds each recover-loop Job List page (see recover).
	recoverPageSize int64 = 500
	// destPodPageSize bounds lookupDestPodNode's Job-pod List: one Job
	// selector matches at most its backoffLimit-0 pod set, and the loop
	// returns the first scheduled pod, so one small page suffices.
	destPodPageSize int64 = 10
)

func (r *Reconciler) reconcileAll(ctx context.Context) error {
	opts := metav1.ListOptions{Limit: reconcilePageSize}
	// Keys seen this pass, used to drop finalizer counters for Migrations that
	// are gone: the same failure repeats on every tick, so the counter must
	// not outlive the object it belongs to.
	seen := map[types.NamespacedName]bool{}
	seenContinue := map[string]struct{}{}
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("list Migrations: %w", err)
		}
		list, err := r.Dynamic.Resource(MigrationGVR).List(ctx, opts)
		if err != nil {
			return fmt.Errorf("list Migrations: %w", err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			key := types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}
			seen[key] = true

			// Deletion path first: runs even when phase is set.
			if obj.GetDeletionTimestamp() != nil {
				r.handleDeletion(ctx, key, obj)
				continue
			}

			// Ensure the finalizer is present before we touch any state, so
			// a race between submit and delete cannot orphan jobs.
			if !hasFinalizer(obj) {
				if err := r.addFinalizer(ctx, obj); err != nil {
					// Retried every tick for every Migration in the cluster,
					// so a missing RBAC rule throttles instead of logging at
					// Error 17 times a minute per migration.
					r.logFinalizerError(key, err)
					continue
				}
				r.clearFinalizerErrors(key)
			}

			// DeepCopy before the goroutine hand-off below: dispatch and
			// recover read obj.Object (specToRequest, status anchors)
			// for the rest of the migration, while the next List
			// reuses this pass's list buffer — a retry would corrupt
			// the in-flight spec under the goroutine's feet.
			snapshot := obj.DeepCopy()
			phase, _, _ := unstructured.NestedString(snapshot.Object, "status", "phase")
			switch {
			case phase == "":
				// Brand-new migration, dispatch. Claim a worker slot
				// before tracking so a full pool leaves the CR
				// untracked for the next poll instead of pinned.
				if !r.tryAcquireWorker() {
					continue
				}
				if !r.markTracking(key) {
					r.releaseWorker()
					continue
				}
				go func() {
					defer r.releaseWorker()
					r.dispatch(ctx, key, snapshot)
				}()
			case !orchestrator.StatusPhase(phase).IsTerminal():
				// In-flight from a previous controller incarnation. Recover
				// by inspecting Job state directly.
				if r.isTracked(key) {
					continue
				}
				if !r.tryAcquireWorker() {
					continue
				}
				if !r.markTracking(key) {
					r.releaseWorker()
					continue
				}
				go func() {
					defer r.releaseWorker()
					r.recover(ctx, key, snapshot)
				}()
			}
		}
		next := list.GetContinue()
		if next != "" {
			if _, dup := seenContinue[next]; dup {
				return fmt.Errorf("list Migrations: pagination made no progress: continue token %q repeated", next)
			}
			seenContinue[next] = struct{}{}
		}
		opts.Continue = next
		if opts.Continue == "" {
			r.pruneFinalizerErrors(seen)
			r.pruneTerminalClaimed(seen)
			return nil
		}
	}
}

// markTracking returns true if the caller is the first to claim key.
// Subsequent calls return false until the goroutine clears tracking.
func (r *Reconciler) markTracking(key types.NamespacedName) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tracking[key]; ok {
		return false
	}
	r.tracking[key] = &track{}
	return true
}

// tryAcquireWorker takes a dispatch/recover slot without blocking.
// A nil workers channel (zero-value Reconciler not built via
// NewReconciler) means unbounded, preserving prior behaviour.
func (r *Reconciler) tryAcquireWorker() bool {
	if r.workers == nil {
		return true
	}
	select {
	case r.workers <- struct{}{}:
		mWorkerBusy.Add(1)
		return true
	default:
		mWorkerSaturatedTotal.Add(1)
		return false
	}
}

// releaseWorker returns a slot taken by tryAcquireWorker.
func (r *Reconciler) releaseWorker() {
	if r.workers == nil {
		return
	}
	select {
	case <-r.workers:
		mWorkerBusy.Add(-1)
	default:
	}
}

func (r *Reconciler) isTracked(key types.NamespacedName) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.tracking[key]
	return ok
}

func (r *Reconciler) untrack(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tracking, key)
}

// claimTerminalOutcome reports whether this process should apply the
// terminal outcome counters for (key, migrationID) exactly once. The first
// caller wins; a duplicate (recovery replay, second dispatch goroutine)
// loses and must skip the counters (post-success side effects use the
// separate outcomeClaimed claim). Empty
// migrationID (dispatch pre-Apply failures) still claims by key: such a CR
// never reaches recovery (no migrationID is persisted), so key alone is
// its dedup identity. A different migrationID under the same key (CR
// recreated after delete) is a new claim.
func (r *Reconciler) claimTerminalOutcome(key types.NamespacedName, migrationID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.terminalClaimed == nil {
		r.terminalClaimed = map[types.NamespacedName]string{}
	}
	if prev, ok := r.terminalClaimed[key]; ok && prev == migrationID {
		return false
	}
	r.terminalClaimed[key] = migrationID
	return true
}

// claimOutcomeSideEffects is claimTerminalOutcome for the post-success
// side-effect set (see outcomeClaimed). Only called with a non-empty
// migrationID (a succeeded migration always has one).
func (r *Reconciler) claimOutcomeSideEffects(key types.NamespacedName, migrationID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.outcomeClaimed == nil {
		r.outcomeClaimed = map[types.NamespacedName]string{}
	}
	if prev, ok := r.outcomeClaimed[key]; ok && prev == migrationID {
		return false
	}
	r.outcomeClaimed[key] = migrationID
	return true
}

// pruneTerminalClaimed drops claims for Migrations absent from a complete
// list pass, bounding the maps by the cluster's live Migration count
// (same bound as finalizerErrs).
func (r *Reconciler) pruneTerminalClaimed(seen map[types.NamespacedName]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.terminalClaimed {
		if !seen[k] {
			delete(r.terminalClaimed, k)
		}
	}
	for k := range r.outcomeClaimed {
		if !seen[k] {
			delete(r.outcomeClaimed, k)
		}
	}
}

// logFinalizerError bumps key's consecutive addFinalizer failure count and
// logs at the transient-failure level for that count.
func (r *Reconciler) logFinalizerError(key types.NamespacedName, err error) {
	r.mu.Lock()
	if r.finalizerErrs == nil {
		r.finalizerErrs = map[types.NamespacedName]int{}
	}
	r.finalizerErrs[key]++
	n := r.finalizerErrs[key]
	r.mu.Unlock()
	slog.Log(context.Background(), logging.TransientLevel(n), "add finalizer failed",
		"migration", key.String(), "error", err, "consecutive_errors", n)
}

// clearFinalizerErrors forgets key's failure count once the finalizer is present.
func (r *Reconciler) clearFinalizerErrors(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.finalizerErrs, key)
}

// pruneFinalizerErrors drops counters for Migrations absent from a complete
// list pass, bounding the map by the cluster's live Migration count.
func (r *Reconciler) pruneFinalizerErrors(seen map[types.NamespacedName]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.finalizerErrs {
		if !seen[key] {
			delete(r.finalizerErrs, key)
		}
	}
}

// setTrackCancel registers cancel under key so handleDeletion can abort
// the dispatch/recover goroutine for that Migration.
func (r *Reconciler) setTrackCancel(key types.NamespacedName, cancel context.CancelFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.tracking[key]; ok {
		t.cancel = cancel
	}
}

// resolveSourcePodDiscovery fills req's SourceNode (and DestIP, or the
// dest scheduling constraints in auto-select mode) from the source pod's
// live state via the Discoverer. Returns an error (already logged + patched
// to the CR by the caller) when resolution fails.
func (r *Reconciler) resolveSourcePodDiscovery(ctx, discoveryCtx context.Context, key types.NamespacedName, req *orchestrator.Request) error {
	if r.Discoverer == nil {
		slog.Error("Migration cannot be resolved: discoverer unavailable", "migration", key.String())
		r.patchFailedStatus(ctx, key, "", "resolve migration", "discoverer unavailable")
		return fmt.Errorf("discoverer unavailable")
	}
	lookupCtx, lookupCancel := context.WithTimeout(discoveryCtx, 30*time.Second)
	defer lookupCancel()
	// One apiserver read for both the node and, in auto-select mode, the
	// scheduling constraints the dest Job inherits: these are two fields of
	// the same Pod, and a second Get would repeat the round trip. In the
	// explicit-destNode branch the dest Node Get is independent of the Pod
	// read (neither input depends on the other, and the dest name is known
	// up front), so issue both concurrently instead of paying two sequential
	// apiserver round trips; error precedence stays pod-first, matching the
	// sequential order, and the node result is discarded in auto-select mode
	// (no dest Get is issued there at all).
	var src orchestrator.SourcePodInfo
	var destIP string
	var srcErr, destErr error
	destNode := norm.NFC.String(req.DestNode)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			if rec := recover(); rec != nil {
				// Stack rides the error so the caller's log line (same goroutine
				// fields) carries it: value-only left the panic site unfindable.
				srcErr = fmt.Errorf("source pod lookup panic: %v\n%s", rec, debug.Stack())
			}
		}()
		src, srcErr = r.Discoverer.LookupSourcePod(lookupCtx, req.SourcePod.Namespace, req.SourcePod.Name)
	}()
	if destNode != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					// Stack rides the error into the caller's log line / status message.
					destErr = fmt.Errorf("dest node lookup panic: %v\n%s", rec, debug.Stack())
				}
			}()
			destIP, destErr = r.Discoverer.LookupNodeInternalIP(lookupCtx, destNode)
		}()
	}
	wg.Wait()
	if srcErr != nil || src.Node == "" {
		lerr := srcErr
		if lerr == nil {
			lerr = fmt.Errorf("source pod node is empty")
		}
		slog.Error("Resolve source pod node failed", "migration", key.String(), "source_pod", req.SourcePod.Namespace+"/"+req.SourcePod.Name, "error", lerr)
		r.patchFailedStatus(ctx, key, "", "resolve source pod node", lerr.Error())
		return lerr
	}
	if destNode != "" && (destErr != nil || destIP == "") {
		lerr := destErr
		if lerr == nil {
			lerr = fmt.Errorf("destination node InternalIP is empty")
		}
		slog.Error("Resolve destination node IP failed", "migration", key.String(), "dest_node", destNode, "error", lerr)
		r.patchFailedStatus(ctx, key, "", "resolve dest node IP", lerr.Error())
		return lerr
	}
	// NFC-canonicalize both spellings at ingestion, mirroring
	// orchestrator.Validate and the NODE_NAME env: a DestNode typed in
	// NFD (macOS) must still find the apiserver's NFC node object and
	// must compare equal to SourceNode below, instead of missing the
	// Get and slipping past the same-node rejection.
	req.SourceNode = norm.NFC.String(src.Node)
	req.DestNode = norm.NFC.String(req.DestNode)
	if req.SourcePod != nil && src.UID != "" {
		req.SourcePod.UID = src.UID
	}

	if req.DestNode == "" {
		// Auto-select mode: copy the source pod's scheduling
		// constraints so the dest Job lands on a compatible node.
		// Merge source pod nodeSelector into any CRD-level destNodeSelector.
		if len(src.NodeSelector) > 0 {
			if req.DestNodeSelector == nil {
				req.DestNodeSelector = make(map[string]string, len(src.NodeSelector))
			}
			for k, v := range src.NodeSelector {
				if _, exists := req.DestNodeSelector[k]; !exists {
					req.DestNodeSelector[k] = v
				}
			}
		}
		req.DestTolerations = src.Tolerations
		// DestIP will be resolved after the dest Job pod is scheduled
		// (inside native.Apply's auto-select path).
		return nil
	}
	req.DestIP = destIP
	if orchestrator.SameNode(req.SourceNode, req.DestNode) {
		slog.Warn("Migration spec invalid: source pod already on destination node", "migration", key.String(), "node", req.SourceNode)
		r.patchFailedStatus(ctx, key, "", "invalid spec", "source pod already runs on destNode")
		return fmt.Errorf("source pod already runs on destNode %s", req.DestNode)
	}
	return nil
}

func (r *Reconciler) dispatch(ctx context.Context, key types.NamespacedName, obj *unstructured.Unstructured) {
	start := r.clock()
	mInflight.Add(1)
	defer mInflight.Add(-1)
	defer r.untrack(key)
	defer func() {
		if rec := recover(); rec != nil {
			mWorkerPanics.Add(1)
			slog.Error("Migration dispatch panic", "migration", key.String(), "panic", rec, "stack", string(debug.Stack()))
		}
	}()

	slog.Info("Dispatching new Migration", "migration", key.String())

	// Budget the whole dispatch up front and register its cancel func
	// before any slow work (spec decode, discovery, Apply). Without this,
	// a Migration deleted during discovery or Apply would find a track
	// entry with no cancel func and could not stop us from creating Jobs
	// for a CR that is already going away.
	jobCtx, cancel := context.WithTimeout(ctx, r.StatusTimeout)
	r.setTrackCancel(key, cancel)
	defer cancel()

	req, err := specToRequest(obj.Object, key.Namespace)
	if err != nil {
		slog.Warn("Migration spec invalid", "migration", key.String(), "error", err)
		r.patchFailedStatusTimed(ctx, key, "", "invalid spec", err.Error(), start)
		return
	}
	if err := r.authorizeImage(req.Image); err != nil {
		slog.Warn("Migration image rejected", "migration", key.String(), "error", err)
		r.patchFailedStatusTimed(ctx, key, "", "image not allowed", err.Error(), start)
		return
	}
	if req.SourcePod != nil {
		if err := r.resolveSourcePodDiscovery(ctx, jobCtx, key, &req); err != nil {
			return
		}
	}
	id, err := r.Orchestrator.Apply(jobCtx, req)
	if err != nil {
		slog.Error("Apply failed", "migration", key.String(), "error", err)
		r.patchFailedStatusTimed(ctx, key, "", "Apply failed", err.Error(), start)
		return
	}
	mDispatched.Add(1)
	defer deleteMigrationProgress(string(id))
	slog.Info("Migration submitted", "migration", key.String(), "migration_id", id, "source_node", req.SourceNode, "dest_node", req.DestNode)
	// This patch is the crash-recovery anchor: it persists status.migrationID
	// + phase=Submitted, which routes a post-restart reconcile into recover()
	// instead of re-dispatching a second set of Jobs against the same VM.
	// A single failed patch followed by a controller crash would silently
	// duplicate the migration, so retry hard before giving up (each failure
	// is logged by patchStatusUpdate). The migration is already running;
	// even after all retries fail we keep watching so later patches can
	// still persist state. The anchor also persists the source pod UID
	// captured at dispatch: recovery replaying source cleanup must
	// delete exactly that pod incarnation, never a same-named
	// replacement the workload controller created after the original.
	anchorUID := ""
	if req.SourcePod != nil {
		anchorUID = req.SourcePod.UID
	}
	r.patchStatusAnchored(ctx, key, orchestrator.StatusUpdate{
		ID:           id,
		Phase:        orchestrator.PhaseSubmitted,
		Message:      "submitted to orchestrator",
		SourcePodUID: anchorUID,
	}, "")

	updates, err := r.Orchestrator.Watch(jobCtx, id)
	if err != nil {
		slog.Error("Watch failed", "migration", key.String(), "migration_id", id, "error", err)
		r.patchFailedStatusTimed(ctx, key, string(id), "Watch failed", err.Error(), start)
		return
	}
	// Keep draining the stream even if we abandon it early (recovered-panic
	// path) so the orchestrator's producer can always finish; see
	// orchestrator.DrainInBackground.
	defer orchestrator.DrainInBackground(updates)
	var lastPhase, lastMessage, lastError string
	// Coalescing state: during bulk RAM transfer the orchestrator emits a
	// PhaseTransferring update per progress marker (ram_transferred changes
	// continuously), and patching each one to the API server produces one
	// etcd write per marker for data only the latest value of matters.
	// Intermediate RAM-only updates are dropped; durable state changes are
	// always patched (see shouldPatchStatusUpdate).
	var lastPatched orchestrator.StatusPhase
	var lastPatchAt time.Time
	// loggedPhase is the phase already reported to the log, so a run logs one
	// line per transition instead of one per watch update.
	var loggedPhase orchestrator.StatusPhase
	for u := range updates {
		errStr := ""
		if u.Error != nil {
			errStr = u.Error.Error()
		}
		if u.Phase != loggedPhase {
			from := string(loggedPhase)
			if from == "" {
				from = "none"
			}
			attrs := []any{"migration", key.String(), "migration_id", id, "from_phase", from, "phase", string(u.Phase)}
			if u.Error != nil {
				slog.Warn("Migration phase transition failed", attrs...)
			} else {
				slog.Info("Migration phase changed", attrs...)
			}
			loggedPhase = u.Phase
		}
		if shouldPatchStatusUpdate(u, r.clock(), lastPatched, lastPatchAt) {
			var patchErr error
			if u.Phase.IsTerminal() {
				patchErr = r.patchStatusUpdateRetry(ctx, key, u, errStr)
			} else {
				patchErr = r.patchStatusUpdate(ctx, key, u, errStr)
			}
			if patchErr == nil {
				lastPatched = u.Phase
				lastPatchAt = r.clock()
			}
		}
		lastPhase = string(u.Phase)
		lastMessage = u.Message
		lastError = errStr
		updateProgressMetrics(u)
	}
	switch lastPhase {
	case string(orchestrator.PhaseSucceeded):
		// Claim once per (key, id): a duplicate dispatch goroutine (or a
		// recovery replay racing this watch) must not recount the outcome.
		// The status patch above is naturally idempotent (same phase).
		if r.claimTerminalOutcome(key, string(id)) {
			mSucceeded.Add(1)
			recordMigrationOutcome(r.clock().Sub(start), "success")
		}
	case string(orchestrator.PhaseFailed):
		if r.claimTerminalOutcome(key, string(id)) {
			mFailed.Add(1)
			recordMigrationOutcome(r.clock().Sub(start), "error")
		}
	default:
		mWatchLost.Add(1)
		// Duration here; the error outcome is counted by
		// patchStatusTerminal below on a successful patch (and stays
		// uncounted there when the write is lost, matching mFailed).
		recordMigrationDuration(r.clock().Sub(start))
		msg := "watch closed without terminal status"
		if lastPhase != "" {
			msg += " (last phase " + lastPhase + ")"
		}
		lastError = msg
		r.patchStatusTerminal(ctx, key, string(id), string(orchestrator.PhaseFailed), msg, "")
	}
	attrs := []any{"migration", key.String(), "migration_id", id, "final_phase", lastPhase, "duration_ms", logging.DurationMS(r.clock().Sub(start))}
	if lastMessage != "" {
		attrs = append(attrs, "message", lastMessage)
	}
	if lastError != "" {
		attrs = append(attrs, "error", lastError)
	}
	if lastPhase == string(orchestrator.PhaseSucceeded) {
		slog.Info("Migration finished", attrs...)
	} else {
		slog.Error("Migration finished", attrs...)
	}
	r.handleMigrationOutcome(key, req, id, lastPhase)
}

// handleMigrationOutcome runs the post-terminal actions after the watch
// loop ends: marking the source-pod controller as adoption-pending,
// optional source-pod cleanup, and optional adoption-pod creation. All
// steps are best-effort; failures are logged, never propagated.
func (r *Reconciler) handleMigrationOutcome(key types.NamespacedName, req orchestrator.Request, id orchestrator.MigrationID, lastPhase string) {
	if lastPhase != string(orchestrator.PhaseSucceeded) {
		return
	}
	// Post-success side effects run exactly once per migration in this
	// process: a recovery replay (or dispatch+recovery race) must not
	// re-delete the source pod, re-mark adoption-pending, or re-create
	// the adoption pod. Separate claim from the terminal counters
	// because recovery claims counters first (patchStatusTerminal) and
	// dispatch counts success itself.
	if !r.claimOutcomeSideEffects(key, string(id)) {
		slog.Info("Terminal outcome side effects already applied; skipping duplicate", "migration", key.String(), "migration_id", id)
		return
	}
	var rsUID types.UID
	// Labels + ownerReferences captured from the source pod BEFORE any
	// cleanup deletes it. createAdoptionPod runs after sourceCleanup, so a
	// re-fetch there hits NotFound on every delete/orphan migration and
	// inheritance would silently never happen; capturing here keeps
	// Strategy A part 1 working for those migrations.
	var srcLabels map[string]string
	var srcOwnerRefs []metav1.OwnerReference
	// Mark the source-pod controller as adoption-pending so the
	// validating webhook denies replacement pods that the controller
	// (RS/STS/DaemonSet/Job) would otherwise spawn the moment the
	// source pod transitions to Failed/Terminated. This MUST run
	// independently of SourceCleanup: with sourceCleanup=none the
	// source pod still ends up in Error (its container is killed when
	// QEMU is paused for migration), and the controller will retry to
	// fill its replica/completion count if we do not mark its UID
	// first. Best-effort: missing Kube clientset, RBAC failure, or
	// pod-already-gone all fall back to "no pending mark", which means
	// the webhook will not deny anything for this migration.
	if req.AdoptVM && r.Kube != nil && req.SourcePod != nil {
		markCtx, markCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer markCancel()
		src, err := r.Kube.CoreV1().Pods(req.SourcePod.Namespace).Get(markCtx, req.SourcePod.Name, metav1.GetOptions{})
		if err != nil {
			// Without the pending mark the webhook cannot deny replacement
			// pods, so surface why marking was skipped instead of failing
			// open silently.
			slog.Warn("Adoption-pending mark skipped: source pod lookup failed",
				"migration", key.String(), "migration_id", id,
				"pod", req.SourcePod.Namespace+"/"+req.SourcePod.Name, "error", err)
		} else {
			srcLabels = maps.Clone(src.Labels)
			srcOwnerRefs = src.OwnerReferences
			for _, o := range src.OwnerReferences {
				if o.Controller != nil && *o.Controller && isManagedPodControllerKind(o.Kind) {
					rsUID = o.UID
					r.pending.Mark(rsUID, string(id))
					slog.Info("Marked source-pod controller as adoption-pending; replacements will be denied by webhook",
						"controller_kind", o.Kind, "controller_uid", rsUID, "migration_id", id)
					break
				}
			}
		}
	}
	if req.SourceCleanup != "" && req.SourceCleanup != orchestrator.SourceCleanupNone {
		if req.SourcePod != nil && r.Discoverer == nil {
			// Otherwise the source pod survives a successful migration holding
			// a dead VM, with no signal beyond the startup-time warning.
			slog.Warn("Source cleanup requested but no discoverer is configured; source pod is left in place",
				"source_pod", req.SourcePod.Namespace+"/"+req.SourcePod.Name, "source_cleanup", req.SourceCleanup)
		}
		if req.SourcePod != nil && r.Discoverer != nil {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cleanupCancel()
			switch req.SourceCleanup {
			case orchestrator.SourceCleanupDelete:
				if err := r.Discoverer.DeletePod(cleanupCtx, *req.SourcePod); err != nil {
					slog.Warn("Source pod delete failed (migration succeeded)", "pod", req.SourcePod.Namespace+"/"+req.SourcePod.Name, "error", err)
				} else {
					slog.Info("Source pod deleted", "pod", req.SourcePod.Namespace+"/"+req.SourcePod.Name)
				}
			case orchestrator.SourceCleanupOrphan:
				if err := r.Discoverer.OrphanAndDeletePod(cleanupCtx, *req.SourcePod); err != nil {
					slog.Warn("Source pod orphan+delete failed (migration succeeded)", "pod", req.SourcePod.Namespace+"/"+req.SourcePod.Name, "error", err)
				} else {
					slog.Info("Source pod orphaned and deleted", "pod", req.SourcePod.Namespace+"/"+req.SourcePod.Name)
				}
			}
		}
	}
	if req.AdoptVM && req.SourcePod != nil {
		adoptCtx, adoptCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer adoptCancel()
		destNode := req.DestNode
		// If auto-scheduled, resolve the dest node from the dest Job's
		// pod. native.Apply only learns the scheduled node after Apply is
		// called (it fills its local Request copy), so the caller's req
		// still has DestNode == "" here.
		if destNode == "" {
			resolved, rerr := r.lookupDestPodNode(adoptCtx, id)
			if rerr != nil || resolved == "" {
				slog.Warn("AdoptVM with auto-scheduled dest: dest node unknown, skipping adoption", "migration", key.String(), "migration_id", id, "error", rerr)
				return
			}
			destNode = resolved
		}
		// Production migration IDs are 16 hex chars; guard the slice for
		// shorter IDs so a malformed ID can never panic the worker.
		// status.migrationID is CR-writer-controlled, so a non-ASCII ID
		// must not be byte-sliced mid-rune (invalid pod name): keep a
		// whole-rune prefix instead.
		idPrefix := string(id)
		if len(idPrefix) > 8 {
			cut := 8
			for cut > 0 && !utf8.RuneStart(idPrefix[cut]) {
				cut--
			}
			idPrefix = idPrefix[:cut]
		}
		adoptName := "adopted-" + idPrefix
		// Wait for the factory to load VMConfig from the migration
		// state or a sandbox persist.json before creating the pod.
		slog.Info("Waiting for factory VMConfig before adoption", "migration", key.String(), "migration_id", id, "delay", adoptionVMConfigDelay.String())
		timer := time.NewTimer(adoptionVMConfigDelay)
		select {
		case <-adoptCtx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			slog.Info("Adoption wait cancelled", "migration", key.String(), "migration_id", id, "error", adoptCtx.Err())
			return
		case <-timer.C:
		}
		// The adoption pod's name is derived from the migration ID, so a
		// second pass over the same migration (recovery re-running the
		// outcome, a retried tick) finds it already there. That is the
		// desired end state, not a failure: only escalate when the pod is
		// genuinely absent.
		if err := r.createAdoptionPod(adoptCtx, req, adoptName, destNode, srcLabels, srcOwnerRefs); err != nil && !apierrors.IsAlreadyExists(err) {
			// The source pod may already be deleted at this point, so a
			// failed adoption-pod create leaves the migrated VM with no
			// owning workload: it survives only inside the dest job's
			// sandbox and dies when that pod is garbage-collected. Escalate
			// so operators can re-create the adoption pod manually.
			slog.Error("Failed to create adoption pod; migrated VM has no adoption pod and will die when the dest job pod is garbage-collected",
				"migration", key.String(), "migration_id", id, "name", adoptName, "node", destNode, "error", err)
			return
		}
		// Deliberately leave the pending mark in place after the
		// adoption pod is created. Live e2e showed RS sometimes deletes the
		// freshly-created adoption pod (RS sees adopted +
		// terminating-source as 2 matches and scales down,
		// often picking adopted) and then RS spawns a new
		// replacement. If we cleared the Mark on adoption
		// success, that replacement would slip through the
		// webhook. The Mark's pendingAdoptionTTL (5m)
		// covers the whole settle window: by the time it
		// expires, RS has long since accepted the adopted
		// pod as its single replica.
		slog.Info("Adoption pod created (pending mark left active until TTL expiry to cover RS settle window)",
			"migration", key.String(), "migration_id", id, "name", adoptName, "node", destNode, "rs_uid", rsUID)
	}
}

const statusPatchTimeout = 30 * time.Second

// recover reattaches to a Migration left in a non-terminal phase by a
// previous controller incarnation. It polls the source/dest Jobs in
// kube-system (located by the katamaran.io/migration-id label) and
// patches .status.phase based on their conditions.
func (r *Reconciler) recover(ctx context.Context, key types.NamespacedName, obj *unstructured.Unstructured) {
	mRecovered.Add(1)
	mInflight.Add(1)
	defer mInflight.Add(-1)
	defer r.untrack(key)
	defer func() {
		if rec := recover(); rec != nil {
			mWorkerPanics.Add(1)
			slog.Error("Migration recover panic", "migration", key.String(), "panic", rec, "stack", string(debug.Stack()))
		}
	}()

	id, _, _ := unstructured.NestedString(obj.Object, "status", "migrationID")
	// dispatch drops its progress entry when the watch goroutine exits. This
	// path publishes the same gauges (see the loop below) but has no such
	// defer, so every recovered migration would stay in the process-global
	// map, and in the /metrics series, for the life of the controller.
	defer deleteMigrationProgress(id)
	slog.Info("Recovering in-flight Migration after controller restart", "migration", key.String(), "migration_id", id)

	if r.Kube == nil {
		slog.Warn("Recovery skipped: no Kube clientset wired", "migration", key.String())
		r.patchStatusTerminal(ctx, key, id, string(orchestrator.PhaseFailed), "controller restarted; recovery unavailable", "")
		return
	}
	if id == "" {
		slog.Error("Recovery failed: no migration ID on status", "migration", key.String())
		r.patchStatusTerminal(ctx, key, "", string(orchestrator.PhaseFailed), "recovery: no migrationID on status", "")
		return
	}

	// Budget recovery like dispatch and register its cancel func before any
	// slow work: without this, handleDeletion finds a track entry with no
	// cancel and CR deletion could not stop this loop: recover would keep
	// polling for up to StatusTimeout and could still run post-success
	// side effects (adoption pod create) for a Migration the user deleted.
	jobCtx, cancel := context.WithTimeout(ctx, r.StatusTimeout)
	r.setTrackCancel(key, cancel)
	defer cancel()

	selector := orchestrator.MigrationIDLabel + "=" + id
	// Per-loop failure counters: both retries below repeat every PollInterval
	// for the whole recovery budget, so they log at the transient level
	// instead of once per tick.
	var listJobErrs, resumeErrs int
	ticker := time.NewTicker(r.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-jobCtx.Done():
		case <-ticker.C:
		}
		if jobCtx.Err() != nil {
			if jobCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
				slog.Error("Recovery timed out waiting for jobs", "migration", key.String(), "migration_id", id, "timeout", r.StatusTimeout)
				patchCtx, patchCancel := context.WithTimeout(ctx, statusPatchTimeout)
				defer patchCancel()
				r.patchStatusTerminal(patchCtx, key, id, string(orchestrator.PhaseFailed), "recovery timed out waiting for jobs", "")
			}
			return
		}
		// Watch-cache read while migrations are live: this loop re-lists
		// every PollInterval for the full recovery budget (up to 4h).
		// Terminal Job conditions land in the watch cache within moments
		// of etcd; on a 5s polling loop a tick of staleness is invisible,
		// while quorum reads would sustain one etcd round-trip per tick
		// per recovering migration (same rationale as native.poll's
		// cacheRead). The terminal branches below are the exception: they
		// patch CR status Failed/Succeeded and run post-success side
		// effects, so each one revalidates under a fresh (quorum) List
		// before acting (see freshJobs below). A stale empty list must
		// never be the sole evidence for "jobs disappeared".
		// Bounded page: a migration-id selector matches at most the two
		// Jobs of one migration, but the List repeats every PollInterval
		// for up to StatusTimeout — cap each response at one page.
		jobs, err := r.Kube.BatchV1().Jobs(orchestrator.DefaultJobNamespace).List(jobCtx, metav1.ListOptions{
			LabelSelector:   selector,
			ResourceVersion: "0",
			Limit:           recoverPageSize,
		})
		if err != nil {
			listJobErrs++
			slog.Log(context.Background(), logging.TransientLevel(listJobErrs),
				"recover: list jobs failed", "migration", key.String(), "migration_id", id,
				"error", err, "consecutive_errors", listJobErrs)
			continue
		}
		listJobErrs = 0
		// Terminal decisions revalidate fresh: the watch-cache list above
		// is only a cheap per-tick probe. Before patching CR status
		// Failed/Succeeded or running post-success side effects, confirm
		// the condition under a quorum read, so a stale cache entry
		// cannot kill a healthy migration or adopt a VM whose dest Job
		// has not actually completed. Non-terminal ticks keep the cheap
		// read, so the quorum cost is paid once per recovery, not per tick.
		freshJobs := func() (*batchv1.JobList, error) {
			return r.Kube.BatchV1().Jobs(orchestrator.DefaultJobNamespace).List(jobCtx, metav1.ListOptions{
				LabelSelector: selector,
				Limit:         recoverPageSize,
			})
		}
		classify := func(list *batchv1.JobList) (src, dest *batchv1.Job) {
			for i := range list.Items {
				j := &list.Items[i]
				switch j.Labels["app.kubernetes.io/component"] {
				case "source":
					src = j
				case "dest":
					dest = j
				}
			}
			return src, dest
		}
		src, dest := classify(jobs)
		freshSrcDest := func() (freshSrc, freshDest *batchv1.Job, ok bool) {
			list, ferr := freshJobs()
			if ferr != nil {
				slog.Warn("recover: fresh revalidation of jobs failed; will retry next tick", "migration", key.String(), "migration_id", id, "error", ferr)
				return nil, nil, false
			}
			fSrc, fDest := classify(list)
			return fSrc, fDest, true
		}
		if dest != nil {
			if cond := orchestrator.TerminalJobCondition(dest); cond != "" {
				// Revalidate before acting on a terminal condition (see
				// freshJobs): a vanished or un-terminal fresh view means
				// the watch-cache entry was stale, so retry next tick
				// instead of patching terminal status from it.
				fSrc, fDest, ok := freshSrcDest()
				if !ok {
					continue
				}
				if fDest == nil || orchestrator.TerminalJobCondition(fDest) != cond {
					continue
				}
				src, dest = fSrc, fDest
			}
			if cond := orchestrator.TerminalJobCondition(dest); cond == batchv1.JobComplete {
				slog.Info("Recovery completed from destination job", "migration", key.String(), "migration_id", id, "dest_job", dest.Name)
				r.patchStatusTerminal(jobCtx, key, id, string(orchestrator.PhaseSucceeded), "recovered: dest job complete", "")
				// Run the documented post-success side effects
				// (sourceCleanup, adoptVM) exactly like the dispatch
				// path: a controller restart mid-migration must not
				// silently drop them.
				req, sErr := specToRequest(obj.Object, key.Namespace)
				if sErr != nil {
					slog.Warn("recover: specToRequest failed; skipping post-success cleanup/adoption", "migration", key.String(), "migration_id", id, "error", sErr)
					return
				}
				// Replay must delete exactly the pod captured at
				// dispatch: the persisted UID distinguishes it from
				// a same-named replacement created after the original
				// was already cleaned up by the prior incarnation.
				if req.SourcePod != nil {
					if uid, _, _ := unstructured.NestedString(obj.Object, "status", "sourcePodUID"); uid != "" {
						req.SourcePod.UID = uid
					}
				}
				r.handleMigrationOutcome(key, req, orchestrator.MigrationID(id), string(orchestrator.PhaseSucceeded))
				return
			} else if cond == batchv1.JobFailed {
				detail, attrs := jobFailureDetails(dest)
				attrs = append([]any{"migration", key.String(), "migration_id", id, "dest_job", dest.Name}, attrs...)
				slog.Error("Recovery failed from destination job", attrs...)
				r.patchStatusTerminal(jobCtx, key, id, string(orchestrator.PhaseFailed), "recovered: dest job failed", detail)
				return
			}
		}
		// Revalidate a Failed source terminal the same way (see above);
		// a fresh live source means the cache was stale, so fall through
		// to the Resume branch on the fresh view instead of failing.
		if dest == nil && src != nil && orchestrator.TerminalJobCondition(src) == batchv1.JobFailed {
			fSrc, fDest, ok := freshSrcDest()
			if !ok {
				continue
			}
			stale := fDest != nil || fSrc == nil || orchestrator.TerminalJobCondition(fSrc) != batchv1.JobFailed
			if stale {
				src, dest = fSrc, fDest
			} else {
				src = fSrc
				detail, attrs := jobFailureDetails(src)
				attrs = append([]any{"migration", key.String(), "migration_id", id, "source_job", src.Name}, attrs...)
				slog.Error("Recovery failed from source job before destination started", attrs...)
				r.patchStatusTerminal(jobCtx, key, id, string(orchestrator.PhaseFailed), "recovered: source job failed before dest started", detail)
				return
			}
		}
		// Source still running but dest never got created: the orchestrator
		// staging goroutine died with the previous controller leader. Re-attempt
		// staging via Orchestrator.Resume; subsequent reconcile ticks will see
		// the new dest Job and fall through to the normal terminal-condition
		// branches above. Resume is idempotent, so calling it on every tick is
		// safe: the counter only bumps on actual create.
		//
		// Pass the spec-derived Request directly: Resume only consults
		// req.ReplayCmdline + the dest-side fields (DestNode, Image, DestQMP)
		// when rendering the dest Job. SourceNode / DestIP are already baked
		// into the running source Job's argv, so the Discoverer round-trip
		// the dispatch path uses would be dead work here.
		if dest == nil && src != nil && orchestrator.TerminalJobCondition(src) == "" {
			req, sErr := specToRequest(obj.Object, key.Namespace)
			if sErr != nil {
				slog.Warn("recover: specToRequest failed; cannot resume", "migration", key.String(), "error", sErr)
				continue
			}
			if err := r.authorizeImage(req.Image); err != nil {
				slog.Warn("Recovery image rejected", "migration", key.String(), "error", err)
				r.patchFailedStatus(jobCtx, key, id, "image not allowed", err.Error())
				return
			}
			created, rErr := r.Orchestrator.Resume(jobCtx, orchestrator.MigrationID(id), req)
			switch {
			case rErr != nil:
				resumeErrs++
				slog.Log(context.Background(), logging.TransientLevel(resumeErrs),
					"recover: Resume failed; will retry next tick", "migration", key.String(),
					"migration_id", id, "error", rErr, "consecutive_errors", resumeErrs)
			default:
				resumeErrs = 0
				if created {
					mResumed.Add(1)
					slog.Info("Recovery: triggered Resume to create destination job", "migration", key.String(), "migration_id", id, "source_job", src.Name)
				}
			}
		}
		if dest == nil && src == nil {
			// An empty watch-cache list is not proof the Jobs are gone:
			// confirm under a fresh read before declaring the migration
			// failed, otherwise a cache blip kills a healthy migration.
			fSrc, fDest, ok := freshSrcDest()
			if !ok {
				continue
			}
			if fSrc != nil || fDest != nil {
				src, dest = fSrc, fDest
				continue
			}
			slog.Error("Recovery failed: source and destination jobs disappeared", "migration", key.String(), "migration_id", id)
			r.patchStatusTerminal(jobCtx, key, id, string(orchestrator.PhaseFailed), "recovered: source/dest jobs disappeared", "")
			return
		}
	}
}

// adoptionVMConfigDelay is how long handleMigrationOutcome waits before
// creating the adoption pod, giving the factory time to load VMConfig
// from the migration state or a sandbox persist.json. var (not const) so
// tests can shrink it.
var adoptionVMConfigDelay = 5 * time.Second

func jobFailureDetails(job *batchv1.Job) (string, []any) {
	cond, ok := orchestrator.LatestTerminalJobCondition(job)
	if !ok {
		return "", nil
	}
	return orchestrator.ConditionFailureDetails(cond)
}

// handleDeletion runs when the user has issued `kubectl delete migration`.
// We call orchestrator.Stop to clean up any in-flight Jobs, then patch
// the CR to remove the finalizer so kube-apiserver can finish deleting.
func (r *Reconciler) handleDeletion(ctx context.Context, key types.NamespacedName, obj *unstructured.Unstructured) {
	if !hasFinalizer(obj) {
		return // nothing to do; kube-apiserver already finished deleting
	}
	id, _, _ := unstructured.NestedString(obj.Object, "status", "migrationID")
	slog.Info("Migration deleted; stopping orchestrator + removing finalizer", "migration", key.String(), "migration_id", id)

	// A tracking entry without a cancel func means dispatch/recover claimed
	// this key but has not yet reached its setTrackCancel call. Removing the
	// finalizer now would let the CR disappear while that goroutine is still
	// unstoppable: it would create Jobs (and later run adoption side effects)
	// for a Migration that no longer exists. Skip this tick; the next
	// reconcile pass re-enters handleDeletion once the cancel is registered
	// (or finds no entry at all if the worker already finished).
	r.mu.Lock()
	if t, ok := r.tracking[key]; ok && t.cancel == nil {
		r.mu.Unlock()
		slog.Debug("Migration deletion deferred one tick: worker has not registered its cancel func yet", "migration", key.String())
		return
	}
	if t, ok := r.tracking[key]; ok && t.cancel != nil {
		t.cancel()
		delete(r.tracking, key)
	}
	r.mu.Unlock()

	if id != "" {
		stopCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := r.Orchestrator.Stop(stopCtx, orchestrator.MigrationID(id))
		cancel()
		if err != nil {
			slog.Warn("Stop failed; retaining finalizer for retry", "migration", key.String(), "migration_id", id, "error", err)
			return
		}
	}
	if err := r.removeFinalizer(ctx, obj); err != nil {
		slog.Error("remove finalizer failed", "migration", key.String(), "error", err)
	} else {
		mDeleted.Add(1)
	}
}

// hasFinalizer returns true if the Migration carries our finalizer.
func hasFinalizer(obj *unstructured.Unstructured) bool {
	for _, f := range obj.GetFinalizers() {
		if f == finalizerName {
			return true
		}
	}
	return false
}

// patchFinalizers issues a merge-patch overwriting the Migration's
// metadata.finalizers slice.
func (r *Reconciler) patchFinalizers(ctx context.Context, obj *unstructured.Unstructured, finalizers []string) error {
	patch := map[string]any{"metadata": map[string]any{"finalizers": finalizers}}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	_, err = r.Dynamic.Resource(MigrationGVR).Namespace(obj.GetNamespace()).Patch(ctx, obj.GetName(), types.MergePatchType, patchBytes, metav1.PatchOptions{})
	return err
}

// addFinalizer patches the Migration to carry our finalizer. A rerun
// against an object that already carries it (stale list snapshot after a
// successful patch) is a no-op, so the finalizer never duplicates.
func (r *Reconciler) addFinalizer(ctx context.Context, obj *unstructured.Unstructured) error {
	if hasFinalizer(obj) {
		return nil
	}
	return r.patchFinalizers(ctx, obj, append(obj.GetFinalizers(), finalizerName))
}

// removeFinalizer patches the Migration to drop our finalizer. Other
// finalizers (if any) are preserved.
func (r *Reconciler) removeFinalizer(ctx context.Context, obj *unstructured.Unstructured) error {
	out := make([]string, 0, len(obj.GetFinalizers()))
	for _, f := range obj.GetFinalizers() {
		if f != finalizerName {
			out = append(out, f)
		}
	}
	return r.patchFinalizers(ctx, obj, out)
}

func (r *Reconciler) authorizeImage(image string) error {
	if r.AllowedImage == "" {
		return fmt.Errorf("trusted migration image is not configured")
	}
	// Compare under NFC: the spec image arrives from the apiserver/CR
	// author (possibly NFD from a macOS client) while AllowedImage comes
	// from the operator's env (NFC). Byte equality would reject the
	// trusted image spelled canonically-equivalent; the fold can only
	// match the exact pinned string, never widen the allowlist (an
	// image differing in any other code point still fails).
	if norm.NFC.String(image) != norm.NFC.String(r.AllowedImage) {
		return fmt.Errorf("spec.image is not allowed")
	}
	return nil
}

// specToRequest extracts the .spec fields into an orchestrator.Request.
//
// crNamespace is the Migration CR's own namespace. Pod references are pinned
// to it because this controller's ServiceAccount acts on pods cluster-wide:
// without the check, a principal allowed to create Migrations in namespace X
// could reference a pod in any other namespace and have the controller migrate
// it away or delete it (spec.sourceCleanup=delete/orphan), escalating
// migration rights into arbitrary-pod disruption across the cluster.
func specToRequest(obj map[string]any, crNamespace string) (orchestrator.Request, error) {
	var req orchestrator.Request
	// Explicit nulls (spec.destNode: null after a JSON round-trip) read as
	// absent: the unstructured accessors reject a nil value as a type
	// error, while every caller treats "unset" and "null" identically.
	obj = withoutNilSpecFields(obj)
	srcNS, _, err := unstructured.NestedString(obj, "spec", "sourcePod", "namespace")
	if err != nil {
		return req, fmt.Errorf("spec.sourcePod.namespace: %w", err)
	}
	srcName, _, err := unstructured.NestedString(obj, "spec", "sourcePod", "name")
	if err != nil {
		return req, fmt.Errorf("spec.sourcePod.name: %w", err)
	}
	if srcNS == "" || srcName == "" {
		return req, fmt.Errorf("spec.sourcePod.{namespace,name} are required")
	}
	// Namespace pin compares under NFC, mirroring parsePodRef: the
	// apiserver registers object keys NFC, so an NFD spelling of the
	// CR's own namespace denotes the same namespace and must not be
	// rejected as foreign (or stored verbatim to miss the later Get).
	if norm.NFC.String(srcNS) != norm.NFC.String(crNamespace) {
		return req, fmt.Errorf("spec.sourcePod.namespace %q must match the Migration's own namespace %q", srcNS, crNamespace)
	}
	req.SourcePod = &orchestrator.PodRef{Namespace: norm.NFC.String(srcNS), Name: norm.NFC.String(srcName)}

	if dstNS, found, err := unstructured.NestedString(obj, "spec", "destPod", "namespace"); err != nil {
		return req, fmt.Errorf("spec.destPod.namespace: %w", err)
	} else if found && dstNS != "" {
		if norm.NFC.String(dstNS) != norm.NFC.String(crNamespace) {
			return req, fmt.Errorf("spec.destPod.namespace %q must match the Migration's own namespace %q", dstNS, crNamespace)
		}
		dstName, _, err := unstructured.NestedString(obj, "spec", "destPod", "name")
		if err != nil {
			return req, fmt.Errorf("spec.destPod.name: %w", err)
		}
		if dstName == "" {
			return req, fmt.Errorf("spec.destPod.name is required when spec.destPod.namespace is set")
		}
		req.DestPod = &orchestrator.PodRef{Namespace: norm.NFC.String(dstNS), Name: norm.NFC.String(dstName)}
	} else if v, found2, _ := unstructured.NestedString(obj, "spec", "destPod", "name"); found2 && v != "" {
		return req, fmt.Errorf("spec.destPod.namespace is required when spec.destPod.name is set")
	}

	if req.DestNode, _, err = unstructured.NestedString(obj, "spec", "destNode"); err != nil {
		return req, fmt.Errorf("spec.destNode: %w", err)
	}
	if req.Image, _, err = unstructured.NestedString(obj, "spec", "image"); err != nil {
		return req, fmt.Errorf("spec.image: %w", err)
	}
	if req.Image == "" {
		return req, fmt.Errorf("spec.image is required")
	}
	if ns, found, err := unstructured.NestedStringMap(obj, "spec", "destNodeSelector"); err != nil {
		return req, fmt.Errorf("spec.destNodeSelector: %w", err)
	} else if found {
		req.DestNodeSelector = ns
	}
	if req.SharedStorage, _, err = unstructured.NestedBool(obj, "spec", "sharedStorage"); err != nil {
		return req, fmt.Errorf("spec.sharedStorage: %w", err)
	}
	if req.ReplayCmdline, _, err = unstructured.NestedBool(obj, "spec", "replayCmdline"); err != nil {
		return req, fmt.Errorf("spec.replayCmdline: %w", err)
	}
	var tunnelModeStr string
	if tunnelModeStr, _, err = unstructured.NestedString(obj, "spec", "tunnelMode"); err != nil {
		return req, fmt.Errorf("spec.tunnelMode: %w", err)
	}
	req.TunnelMode = migcontract.TunnelMode(tunnelModeStr)
	if req.DowntimeMS, err = nestedSpecInt(obj, "downtimeMS"); err != nil {
		return req, fmt.Errorf("spec.downtimeMS: %w", err)
	}
	if req.AutoDowntime, _, err = unstructured.NestedBool(obj, "spec", "autoDowntime"); err != nil {
		return req, fmt.Errorf("spec.autoDowntime: %w", err)
	}
	if req.AutoDowntimeFloorMS, err = nestedSpecInt(obj, "autoDowntimeFloorMS"); err != nil {
		return req, fmt.Errorf("spec.autoDowntimeFloorMS: %w", err)
	}
	if req.CNIConvergenceDelaySeconds, err = nestedSpecInt(obj, "cniConvergenceDelaySeconds"); err != nil {
		return req, fmt.Errorf("spec.cniConvergenceDelaySeconds: %w", err)
	}
	if req.MultifdChannels, err = nestedSpecInt(obj, "multifdChannels"); err != nil {
		return req, fmt.Errorf("spec.multifdChannels: %w", err)
	}
	if req.PodWaitTimeoutSeconds, err = nestedSpecInt(obj, "podWaitTimeoutSeconds"); err != nil {
		return req, fmt.Errorf("spec.podWaitTimeoutSeconds: %w", err)
	}
	var sourceCleanupStr string
	if sourceCleanupStr, _, err = unstructured.NestedString(obj, "spec", "sourceCleanup"); err != nil {
		return req, fmt.Errorf("spec.sourceCleanup: %w", err)
	}
	req.SourceCleanup = orchestrator.SourceCleanup(sourceCleanupStr)
	if req.AdoptVM, _, err = unstructured.NestedBool(obj, "spec", "adoptVM"); err != nil {
		return req, fmt.Errorf("spec.adoptVM: %w", err)
	}
	// SourceNode + DestIP are not in the CRD spec: Reconciler.dispatch
	// looks them up via the injected Discoverer before calling Apply.
	return req, nil
}

// nestedSpecInt reads an integer .spec field. Unstructured ints decode as
// int64; Request fields are int. A missing field yields 0, which is also
// the zero value the caller's fresh Request starts from. A present but
// wrong-typed field (e.g. a string where the CRD schema requires an
// integer) returns the NestedInt64 error instead of silently becoming 0,
// so a malformed CR fails dispatch with a named field rather than
// migrating with a defaulted budget the operator never asked for.
func nestedSpecInt(obj map[string]any, field string) (int, error) {
	v, _, err := unstructured.NestedInt64(obj, "spec", field)
	if err != nil {
		return 0, err
	}
	// int is 32-bit on 386/arm. int(v) would silently wrap a value past
	// MaxInt32 (e.g. downtimeMS=4294967297 -> 1ms) instead of failing like
	// the wrong-typed case above. Reject out-of-int-range values on every
	// platform so the failure mode does not depend on GOARCH.
	if v > int64(math.MaxInt) || v < int64(math.MinInt) {
		return 0, fmt.Errorf("spec.%s: value %d out of range for int", field, v)
	}
	return int(v), nil
}

// statusPatchAttempts bounds the retry budget for status writes.
const statusPatchAttempts = 6

// statusPatchBackoffBase is the first wait between status patch attempts;
// each subsequent wait doubles it. The five waits the budget allows sum to
// 15.5s.
const statusPatchBackoffBase = 500 * time.Millisecond

// statusPatchBackoff is a var so tests can shrink the waits.
var statusPatchBackoff = func(attempt int) time.Duration {
	// Saturate instead of shifting unchecked: attempt is bounded by
	// statusPatchAttempts today (max shift 4), but a bare << wraps to 0
	// or negative once the shift passes the duration's bit width, and
	// negative attempt (uint conversion) shifts by a huge amount.
	if attempt < 0 {
		attempt = 0
	}
	// 500ms << 32 already exceeds any sane wait; cap the shift so the
	// result saturates at a large positive duration, never wraps.
	if attempt > 20 {
		attempt = 20
	}
	return statusPatchBackoffBase << uint(attempt)
}

// patchStatusRetry patches the status with exponential backoff until it
// succeeds, ctx ends, or the attempt budget runs out. Used where the
// persisted status is the only record of a side effect (Job creation) that
// must survive a controller restart. Returns the last error, nil on success.
func (r *Reconciler) patchStatusRetry(ctx context.Context, key types.NamespacedName, migrationID, phase, message, errStr string) error {
	return r.patchStatusUpdateRetry(ctx, key, orchestrator.StatusUpdate{
		ID:      orchestrator.MigrationID(migrationID),
		Phase:   orchestrator.StatusPhase(phase),
		Message: message,
	}, errStr)
}

// patchStatusAnchored is patchStatusRetry for the Submitted anchor: it
// also persists the source pod UID captured at dispatch, so a restart
// recovery replaying source cleanup deletes exactly the migrated pod
// incarnation instead of any same-named replacement.
func (r *Reconciler) patchStatusAnchored(ctx context.Context, key types.NamespacedName, u orchestrator.StatusUpdate, errStr string) error {
	return r.patchStatusUpdateRetry(ctx, key, u, errStr)
}

// patchStatusTerminal writes a terminal phase to the Migration status and
// owns the reporting. patchStatusRetry already logs every individual patch
// attempt, but the caller cannot tell an exhausted retry budget from a
// success unless it inspects the return value, and discarding it leaves the
// CR in a non-terminal phase forever: the migration looks in flight while
// its Jobs are done, and the next controller restart recovers it as if it
// were still running. This is the call site for every terminal transition.
func (r *Reconciler) patchStatusTerminal(ctx context.Context, key types.NamespacedName, migrationID, phase, message, errStr string) {
	// Claim before patching: a concurrent duplicate (recovery replay vs
	// dispatch watch-lost) must count the outcome once even if both
	// patches succeed. The loser still patches (same terminal phase, a
	// naturally idempotent write) so a lost first patch is not fatal.
	claimed := r.claimTerminalOutcome(key, migrationID)
	err := r.patchStatusRetry(ctx, key, migrationID, phase, message, errStr)
	if err == nil {
		if !claimed {
			return
		}
		// Count the outcome here so every terminal path (recover success/
		// failure, watch-lost) lands in results_by_outcome exactly once.
		// Dispatch's own failures go through patchFailedStatus instead and
		// are counted there.
		if phase == string(orchestrator.PhaseSucceeded) {
			mSucceeded.Add(1)
			mResultsByOutcome.Add("success", 1)
		} else if phase == string(orchestrator.PhaseFailed) {
			mFailed.Add(1)
			mResultsByOutcome.Add("error", 1)
		}
		return
	}
	mTerminalPatchLost.Add(1)
	slog.Error("Terminal status patch exhausted its retry budget; Migration CR stays in its previous phase",
		"migration", key.String(), "migration_id", migrationID, "phase", phase, "message", message, "error", err)
}

func (r *Reconciler) patchStatusUpdateRetry(ctx context.Context, key types.NamespacedName, u orchestrator.StatusUpdate, errStr string) error {
	ctx, cancel := context.WithTimeout(ctx, statusPatchTimeout)
	defer cancel()
	if u.When.IsZero() {
		u.When = r.clock()
	}
	var err error
	for attempt := 0; attempt < statusPatchAttempts; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(statusPatchBackoff(attempt - 1))
			select {
			case <-ctx.Done():
				timer.Stop()
				return fmt.Errorf("patch status %s for %s interrupted: %w", u.Phase, key, ctx.Err())
			case <-timer.C:
			}
		}
		if err = r.patchStatusUpdate(ctx, key, u, errStr); err == nil {
			return nil
		}
	}
	return fmt.Errorf("patch status %s for %s failed after %d attempts: %w", u.Phase, key, statusPatchAttempts, err)
}

func (r *Reconciler) patchFailedStatus(ctx context.Context, key types.NamespacedName, migrationID, message, errStr string) {
	// Claim once per (key, migrationID): a replayed dispatch failure must
	// not count (or patch) twice. The patch still runs for the loser.
	claimed := r.claimTerminalOutcome(key, migrationID)
	// Count the failure even when the status patch is lost: the migration
	// did fail, and the results counter is the burn-rate input. Only the
	// CR phase stays stale in that case (mTerminalPatchLost tracks it).
	if claimed {
		mFailed.Add(1)
		mResultsByOutcome.Add("error", 1)
	}
	if err := r.patchStatusRetry(ctx, key, migrationID, string(orchestrator.PhaseFailed), message, errStr); err != nil {
		mTerminalPatchLost.Add(1)
		slog.Error("Terminal status patch exhausted its retry budget; Migration CR stays in its previous phase",
			"migration", key.String(), "migration_id", migrationID, "phase", string(orchestrator.PhaseFailed), "message", message, "error", err)
	}
}

// patchFailedStatusTimed is patchFailedStatus for dispatch paths that know
// when the migration started: it also records the elapsed duration so a
// fail-fast rejection (invalid spec, denied image) does not skew the
// duration histogram with a fabricated zero.
func (r *Reconciler) patchFailedStatusTimed(ctx context.Context, key types.NamespacedName, migrationID, message, errStr string, start time.Time) {
	if r.claimTerminalOutcome(key, migrationID) {
		mFailed.Add(1)
		recordMigrationOutcome(r.clock().Sub(start), "error")
	}
	if err := r.patchStatusRetry(ctx, key, migrationID, string(orchestrator.PhaseFailed), message, errStr); err != nil {
		mTerminalPatchLost.Add(1)
		slog.Error("Terminal status patch exhausted its retry budget; Migration CR stays in its previous phase",
			"migration", key.String(), "migration_id", migrationID, "phase", string(orchestrator.PhaseFailed), "message", message, "error", err)
	}
}

// progressPatchInterval is the minimum spacing between coalesced status
// patches during a single phase. RAM-transfer progress markers arrive every
// few seconds for up to hours (storage sync is budgeted 2h, RAM migration 1h);
// patching each marker to the API server would sustain one etcd write per
// marker. Intermediate values have no consumers: only the latest RAM counters
// are ever displayed, so dropping all but one patch per interval loses nothing.
const progressPatchInterval = 10 * time.Second

// shouldPatchStatusUpdate reports whether an incoming StatusUpdate must be
// patched to the Migration CR rather than coalesced away. Terminal phases,
// phase transitions, error-bearing updates, and one-shot downtime facts are
// always patched; within a phase only RAM-progress refreshes are throttled to
// one per progressPatchInterval.
// now is the caller's clock reading, passed in rather than read here:
// the decision is a pure function of (u, now, lastPatched, lastPatchAt),
// so a replayed update stream coalesces identically every run.
func shouldPatchStatusUpdate(u orchestrator.StatusUpdate, now time.Time, lastPatched orchestrator.StatusPhase, lastPatchAt time.Time) bool {
	if u.Phase.IsTerminal() || u.Phase != lastPatched {
		return true
	}
	if u.Error != nil || u.AppliedDowntimeMS > 0 || u.DowntimeMS > 0 {
		return true // durable one-shot facts, not just RAM counters
	}
	return now.Sub(lastPatchAt) >= progressPatchInterval
}

// patchStatusUpdate issues a JSON merge patch against the Migration's status
// subresource. Callers whose persisted state must survive a controller restart
// (dispatch's Submitted anchor) use patchStatusRetry instead, which retries
// with backoff; every other caller tolerates a lost write.
func (r *Reconciler) patchStatusUpdate(ctx context.Context, key types.NamespacedName, u orchestrator.StatusUpdate, errStr string) error {
	status := map[string]any{
		"phase":   string(u.Phase),
		"message": nil,
		"error":   nil,
	}
	if u.ID != "" {
		status["migrationID"] = string(u.ID)
	}
	if u.Message != "" {
		status["message"] = sanitizeStatusText(u.Message)
	}
	if errStr != "" {
		status["error"] = sanitizeStatusText(errStr)
	}
	if u.RAMTransferred > 0 || u.RAMTotal > 0 {
		status["ramTransferred"] = u.RAMTransferred
		status["ramTotal"] = u.RAMTotal
	}
	if u.DowntimeMS > 0 {
		status["actualDowntimeMS"] = u.DowntimeMS
	}
	if u.AppliedDowntimeMS > 0 {
		status["appliedDowntimeMS"] = u.AppliedDowntimeMS
	}
	if u.RTTMS > 0 {
		status["rttMS"] = u.RTTMS
	}
	if u.AutoDowntime {
		status["autoDowntime"] = true
	}
	if u.SourcePodUID != "" {
		status["sourcePodUID"] = u.SourcePodUID
	}
	// Sub-second precision, matching the dashboard history stamps: the
	// second-precision RFC3339 layout truncates, so a consumer recomputing
	// the interval from the two stamps gets an answer up to a second away
	// from the true elapsed time (a 200ms migration straddling a second
	// boundary reads as 1s).
	if u.Phase == orchestrator.PhaseSubmitted {
		startedAt := u.When
		if startedAt.IsZero() {
			startedAt = r.clock()
		}
		status["startedAt"] = startedAt.UTC().Format(time.RFC3339Nano)
	}
	if u.Phase == orchestrator.PhaseSucceeded || u.Phase == orchestrator.PhaseFailed {
		completedAt := u.When
		if completedAt.IsZero() {
			completedAt = r.clock()
		}
		status["completedAt"] = completedAt.UTC().Format(time.RFC3339Nano)
	}
	patch := map[string]any{"status": status}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	_, err = r.Dynamic.Resource(MigrationGVR).Namespace(key.Namespace).Patch(ctx, key.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}, "status")
	if err != nil {
		mStatusPatchErrs.Add(1)
		slog.Error("patch status failed", "migration", key.String(), "error", err)
	}
	return err
}

// lookupDestPodNode returns spec.nodeName of the first scheduled pod
// belonging to the migration's destination Job. Pods carry the Job's
// batch.kubernetes.io/job-name label (injected by the Job controller);
// the migration-id label lives only on the Job object itself.
func (r *Reconciler) lookupDestPodNode(ctx context.Context, id orchestrator.MigrationID) (string, error) {
	if r.Kube == nil {
		return "", fmt.Errorf("no Kube clientset wired")
	}
	pods, err := r.Kube.CoreV1().Pods(orchestrator.DefaultJobNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "batch.kubernetes.io/job-name=" + orchestrator.DestJobName(id),
		Limit:         destPodPageSize,
		// Quorum read (no ResourceVersion "0"): the node name returned
		// here selects where the adoption pod is created and the VM is
		// re-parented. A watch-cache hit can name a pod scheduled under
		// a previous attempt (Job retry re-created the pod on another
		// node), sending adoption to the wrong node with no retry
		// signal. This is a once-per-terminal read, not a poll tick.
	})
	if err != nil {
		return "", err
	}
	for i := range pods.Items {
		if n := pods.Items[i].Spec.NodeName; n != "" {
			return n, nil
		}
	}
	return "", nil
}

// createAdoptionPod creates a minimal Kata pod on the destination node.
// Its runtimeClassName (katamaran-adopted) dispatches to the
// containerd-shim-katamaran-adopted-v2 shim, which adopts the surviving
// migrated QEMU re-parented into /sys/fs/cgroup/katamaran-adopted by the
// dest job, instead of cold-booting a fresh VM. The pause container is
// just a placeholder: the real workload is already running inside the
// migrated VM. When the katamaran-adopted RuntimeClass is not installed
// (config/crd/runtimeclass-adopted.yaml never applied — INSTALL.md does
// not install it), the pod falls back to kata-qemu and cold-boots a fresh
// VM rather than sitting Pending on a reference that can never resolve.
// The SandboxID annotation is stamped either way: kata-qemu ignores it.
//
// srcLabels/srcOwnerRefs carry the source pod's identity captured before
// sourceCleanup deleted it (see handleMigrationOutcome). When both are
// empty and r.Kube is wired, they are re-fetched live; that fallback only
// succeeds when the source pod still exists.
//
// Strategy A part 1 (label/owner inheritance): when the source pod was
// owned by a ReplicaSet (i.e. part of a Deployment), copy its
// labels (including the Deployment selector label and the
// pod-template-hash that the RS uses to count its replicas) and its
// ownerReferences. The RS sees the adoption pod as one of its own
// pods, so once the source is deleted the replica count stays at the
// desired value and no replacement is spawned. Without this, the RS
// would create a fresh cold pod on the source node alongside the
// adopted pod on the destination, leaving the Deployment with two
// VMs (the migrated one inside the adoption pod and a brand-new one).
//
// Note: a 5s race window remains between source-pod delete and
// adoption-pod create. During that window the RS sees zero matching
// pods and may spawn a replacement. Strategy A part 2 (validating
// admission webhook) closes that window. Without the webhook, the
// label/owner inheritance still avoids the steady-state "two pods"
// problem on retries: the next reconcile sees the spurious replacement
// + the adopted pod and the RS will pick one to delete (RS does not
// know which carries the migrated VM, so this is best-effort
// pre-webhook).
func (r *Reconciler) createAdoptionPod(ctx context.Context, req orchestrator.Request, name, destNode string, srcLabels map[string]string, srcOwnerRefs []metav1.OwnerReference) error {
	labels := map[string]string{
		"app.kubernetes.io/name":       "katamaran",
		"app.kubernetes.io/version":    buildinfo.Version,
		"app.kubernetes.io/component":  "adopted-vm",
		"app.kubernetes.io/part-of":    "katamaran",
		"app.kubernetes.io/managed-by": "katamaran-mgr",
		"katamaran.io/source-pod":      req.SourcePod.Name,
	}
	var ownerRefs []metav1.OwnerReference
	if len(srcLabels) > 0 || len(srcOwnerRefs) > 0 {
		for k, v := range srcLabels {
			labels[k] = v
		}
		ownerRefs = srcOwnerRefs
	} else if r.Kube != nil {
		src, err := r.Kube.CoreV1().Pods(req.SourcePod.Namespace).Get(ctx, req.SourcePod.Name, metav1.GetOptions{})
		switch {
		case err == nil:
			for k, v := range src.Labels {
				labels[k] = v
			}
			ownerRefs = src.OwnerReferences
		case apierrors.IsNotFound(err):
			slog.Debug("createAdoptionPod: source pod already gone; creating without label/owner inheritance",
				"pod", req.SourcePod.Namespace+"/"+req.SourcePod.Name)
		default:
			slog.Warn("createAdoptionPod: source-pod lookup failed; proceeding without label/owner inheritance",
				"pod", req.SourcePod.Namespace+"/"+req.SourcePod.Name, "error", err)
		}
	}

	// labels must be map[string]any: the dynamic fake (and any
	// DeepCopy of this Unstructured) panics on map[string]string via
	// runtime.DeepCopyJSONValue, even though both marshal identically.
	labelsAny := make(map[string]any, len(labels))
	for k, v := range labels {
		labelsAny[k] = v
	}
	meta := map[string]any{
		"name":      name,
		"namespace": req.SourcePod.Namespace,
		"labels":    labelsAny,
		"annotations": map[string]any{
			// The katamaran-adopted shim reads this annotation from the
			// pod's OCI bundle config.json to pick which surviving QEMU
			// (under adopt.CgroupRoot/<id>/) to adopt. DefaultSandboxID is
			// the fixed sandbox id the dest job template uses; if a future
			// release parameterises that per-migration, plumb the actual id
			// through here.
			adopt.SandboxIDAnnotation: adopt.DefaultSandboxID,
		},
	}
	if len(ownerRefs) > 0 {
		refs := make([]any, 0, len(ownerRefs))
		for _, o := range ownerRefs {
			ref := map[string]any{
				"apiVersion": o.APIVersion,
				"kind":       o.Kind,
				"name":       o.Name,
				"uid":        string(o.UID),
			}
			if o.Controller != nil {
				ref["controller"] = *o.Controller
			}
			if o.BlockOwnerDeletion != nil {
				ref["blockOwnerDeletion"] = *o.BlockOwnerDeletion
			}
			refs = append(refs, ref)
		}
		meta["ownerReferences"] = refs
	}
	pod := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   meta,
			"spec": map[string]any{
				// runtimeClassName: katamaran-adopted dispatches to
				// containerd-shim-katamaran-adopted-v2, which adopts
				// the surviving migrated QEMU (Approach E step 1
				// re-parented it into /sys/fs/cgroup/katamaran-adopted)
				// instead of cold-booting a fresh VM. Falls back to
				// kata-qemu when the RuntimeClass is not installed.
				"runtimeClassName": r.adoptionRuntimeClass(ctx),
				"nodeName":         destNode,
				// pause never calls the apiserver; mounting the default
				// SA token only hands the adopted VM a credential.
				"automountServiceAccountToken": false,
				// pause ships no USER, so without this floor kubelet runs
				// it as root. Values mirror scripts/manifests/pod-*.yaml.
				// The real workload is the adopted VM; pause only holds
				// the sandbox, so the requests stay QoS floor only.
				"securityContext": map[string]any{
					"runAsNonRoot": true,
					"runAsUser":    int64(65534),
					"runAsGroup":   int64(65534),
					"seccompProfile": map[string]any{
						"type": "RuntimeDefault",
					},
				},
				"containers": []any{
					map[string]any{
						"name": "vm",
						// Digest-pinned like scripts/manifests/pod-*.yaml: a
						// floating tag lets a re-pull change the sandbox image
						// with no commit saying so, or swap the sandbox
						// holder under a running adoption with no commit.
						"image": "registry.k8s.io/pause:3.9@sha256:7031c1b283388d2c2e09b57badb803c05ebed362dc88d84b480cc47f72a21097",
						"resources": map[string]any{
							"requests": map[string]any{"cpu": "1m", "memory": "4Mi"},
							"limits":   map[string]any{"cpu": "10m", "memory": "16Mi"},
						},
						"securityContext": map[string]any{
							"allowPrivilegeEscalation": false,
							"readOnlyRootFilesystem":   true,
							"runAsNonRoot":             true,
							"runAsUser":                int64(65534),
							"runAsGroup":               int64(65534),
							"capabilities": map[string]any{
								"drop": []any{"ALL"},
							},
							"seccompProfile": map[string]any{
								"type": "RuntimeDefault",
							},
						},
					},
				},
			},
		},
	}

	podGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	_, err := r.Dynamic.Resource(podGVR).Namespace(req.SourcePod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	return nil
}

// adoptionRuntimeClass resolves the adoption pod's RuntimeClass. The
// katamaran-adopted RuntimeClass dispatches to the adopting shim; it is
// opt-in (config/crd/runtimeclass-adopted.yaml) and INSTALL.md does not
// install it, so a hard reference would leave every adoption pod
// Pending with "runtimeClass not found" on a standard install. Probe
// it when a typed client is wired; only a NotFound falls back to
// kata-qemu (cold-boot) — any other error keeps katamaran-adopted so a
// transient apiserver blip cannot silently downgrade an adoption the
// operator explicitly enabled. With no typed client (unit tests) the
// adopting class is assumed, preserving the pre-fallback behaviour.
func (r *Reconciler) adoptionRuntimeClass(ctx context.Context) string {
	const adopting = "katamaran-adopted"
	if r == nil || r.Kube == nil {
		return adopting
	}
	_, err := r.Kube.NodeV1().RuntimeClasses().Get(ctx, adopting, metav1.GetOptions{})
	switch {
	case err == nil:
		return adopting
	case apierrors.IsNotFound(err):
		slog.Info("katamaran-adopted RuntimeClass not installed; adoption pod falls back to kata-qemu (cold-boot)", "runtimeClass", adopting)
		return "kata-qemu"
	default:
		slog.Warn("RuntimeClass lookup failed; assuming katamaran-adopted", "runtimeClass", adopting, "error", err)
		return adopting
	}
}
