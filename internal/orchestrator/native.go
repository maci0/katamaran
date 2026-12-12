package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"github.com/maci0/katamaran/internal/migcontract"
	"log/slog"
	"math"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maci0/katamaran/internal/logging"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// native is the client-go implementation of Orchestrator. It renders the
// source/dest Job manifests in process from embedded templates, submits
// them via clientset, and reports status by polling Job conditions.
//
// What it covers today:
//
//   - Apply / Watch / Stop for both legacy explicit-fields and pod-picker
//     mode requests.
//   - Status updates: PhaseSubmitted on submit, PhaseDestStarting /
//     PhaseSrcStarting as each side's Job is created, PhaseTransferring once
//     the source Job becomes Active/Ready (and from source
//     KATAMARAN_PROGRESS log markers when available), PhaseCutover from the
//     source KATAMARAN_PHASE marker (VM paused, downtime window open),
//     PhaseSucceeded when the destination Job reaches condition=Complete,
//     and PhaseFailed when the destination fails or the source fails
//     without a successful handover.
//
// Limitations: only structured KATAMARAN_PROGRESS / KATAMARAN_RESULT /
// KATAMARAN_DOWNTIME_LIMIT marker lines are tailed from the source pod. Full
// per-pod log streaming for the dashboard log pane is not implemented.
//
// ReplayCmdline support: when the request has ReplayCmdline=true, the
// orchestrator submits the source Job first, waits for its pod to be
// scheduled, then submits the dest Job with `--replay-cmdline-from-pod
// <ns>/<srcPod>` appended. The dest binary fetches the source's QEMU
// cmdline by reading the source pod's log via the in-cluster apiserver
// (KATAMARAN_CMDLINE_B64 marker).
//
// Use New for the in-cluster path; tests construct newFromClient directly.
type native struct {
	client    kubernetes.Interface
	namespace string
	// podWaitTimeout is atomic: SetPodWaitTimeout (mgr startup) and
	// waitForJobPod (in-flight Applies) have no ordering guarantee, so a
	// plain Duration field would race if the setter ever moved later.
	podWaitTimeout atomic.Int64 // nanoseconds; default for firstSourcePod; overridden by Request.PodWaitTimeoutSeconds
	ids            idSource     // migration ID minting; newID unless a test injects one
	// clock is the wall clock inflightForSourcePod's deadline expiry and
	// every StatusUpdate.When stamp (Apply, poll, tailProgress) run on.
	// Production uses time.Now (virtualized by testing/synctest in
	// replay_test.go, so no substitution is needed there); a non-synctest
	// replay with a scripted Job fixture substitutes a fixed reading,
	// making the expired/not-expired guard decision and every emitted
	// stamp byte-identical across replays instead of leaking real elapsed
	// time into persisted CR status. Same seam shape as ids above and
	// controller.Reconciler.now.
	clock func() time.Time

	mu       sync.Mutex
	inflight map[MigrationID]*nativeRun
	// dedupMu serializes the duplicate-source-pod check against the first
	// Job submit of an Apply (see createUnlessInFlight). Held only across
	// that one List and one Create, never across a pod-scheduling wait.
	dedupMu sync.Mutex
}

type nativeRun struct {
	srcJob                string
	destJob               string
	podWaitTimeoutSeconds int // per-request override; 0 = use orchestrator default
	// updates is the single producer-side intake. A per-run dispatcher
	// goroutine fans each update out to every Watch subscriber's own
	// channel, so two Watch callers cannot steal updates from each
	// other. Subscribers receive the recorded history first.
	updates    chan StatusUpdate
	cancel     context.CancelFunc
	finished   chan struct{}
	closeOnce  sync.Once
	sendMu     sync.RWMutex
	dispatchMu sync.Mutex
	history    []StatusUpdate
	subs       map[chan StatusUpdate]struct{}
	// subStops holds each subscriber's context.AfterFunc stop, keyed
	// like subs. Subscribe is the only production caller of
	// context.AfterFunc whose stop it discards: without releasing it
	// here, the ctx retains the run (and the run's closure retains
	// the channel) until the caller's ctx is cancelled, even after
	// dispatch has closed the subscription. Entries merge away with
	// subs in unsubscribe/dispatch-end below.
	subStops map[chan StatusUpdate]func() bool
	dispOnce sync.Once
	dispDone bool

	// srcPodName caches the source pod resolved by tailProgress /
	// stageThenStartDest (guarded by resultMu) so succeededUpdate's
	// final scrape fetches its log directly instead of re-running the
	// pod-resolution wait inside its 5s budget.
	srcPodName string

	// resultMu guards the fields below. tailProgress writes them when it
	// scrapes a KATAMARAN_RESULT marker; poll reads them when emitting
	// PhaseSucceeded so the final StatusUpdate carries actual downtime
	// and final RAM totals.
	resultMu             sync.Mutex
	resultCaptured       bool
	resultDowntime       int64
	resultRAMTransferred int64
	resultRAMTotal       int64

	// Downtime-limit marker captured from the source pod log before the
	// cutover. Populated by tailProgress when it sees
	// KATAMARAN_DOWNTIME_LIMIT, surfaced by succeededUpdate too.
	downtimeCaptured bool
	appliedDowntime  int64
	rttMS            int64
	autoDowntime     bool
}

// New builds an Orchestrator. It uses the in-cluster service account when
// running inside a pod, falling back to a kubeconfig (the given path, or the
// default KUBECONFIG/~/.kube/config rules when empty) for out-of-cluster use.
func New(kubeconfig string) (Orchestrator, error) {
	cfg, err := LoadRESTConfig(kubeconfig)
	if err != nil {
		return nil, err
	}
	return newFromRestConfig(cfg)
}

// LoadRESTConfig resolves a *rest.Config: in-cluster service account first,
// then a kubeconfig file (explicit path, or the default loading rules when
// empty). Shared by the orchestrator/discoverer constructors and katamaran-mgr.
func LoadRESTConfig(kubeconfig string) (*rest.Config, error) {
	// TrimSpace matches the value trims in katamaran-mgr and the dashboard
	// (and factory.discovererWithKubeconfig before NewDiscoverer): a
	// padded --kubeconfig must not become a literal filename with spaces
	// that fails later with a "no such file" naming neither the flag nor
	// the padding. Trim and store, so the explicit path outside a pod and
	// the in-cluster warning below both see the trimmed value.
	//
	// A whitespace-only value is not the same as unset: the operator set
	// the flag (template rendering can pad a value away), so fail fast
	// naming it instead of silently falling back to in-cluster/default
	// loading rules, which would run against different credentials than
	// requested. Empty remains "in-cluster, or default kubeconfig".
	if strings.TrimSpace(kubeconfig) == "" && kubeconfig != "" {
		return nil, fmt.Errorf("kubeconfig: value %q is empty after trimming whitespace; pass a path or omit --kubeconfig", kubeconfig)
	}
	kubeconfig = strings.TrimSpace(kubeconfig)
	if cfg, err := rest.InClusterConfig(); err == nil {
		if kubeconfig != "" {
			// In-cluster wins, so an operator who passed --kubeconfig
			// inside a pod would otherwise never learn which credentials
			// were actually used.
			slog.Warn("In-cluster service account in use; ignoring --kubeconfig", "kubeconfig", kubeconfig, "host", cfg.Host)
		}
		return cfg, nil
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig: %w", err)
	}
	return cfg, nil
}

func newFromRestConfig(cfg *rest.Config) (*native, error) {
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("clientset: %w", err)
	}
	return newFromClient(cs), nil
}

const defaultPodWaitTimeout = 60 * time.Second

// jobPollInterval is the cadence of every controller-side poll loop over Job
// and Pod state: the source log tail, the dest pod wait, and poll's own Job
// inspection. One cadence keeps poll's sourceFailGrace reasoning (a tick of
// staleness must stay well inside the grace window) true for all three.
const jobPollInterval = 2 * time.Second

// jobPodPageSize bounds each waitForJobPod List page. A Job's pods match
// one job-name selector and backoffLimit is 0, so at most a couple of pods
// ever match; the cap only stops the per-tick (2s) polling List from
// transferring an unbounded response if selector handling ever regresses.
// The loop returns on the first pick hit, so one page suffices.
const jobPodPageSize int64 = 10

// logScannerInitBuf is the initial capacity of the reused log-line scanner
// buffer, and logScannerMaxBuf its hard cap.
const (
	logScannerInitBuf = 64 * 1024
	logScannerMaxBuf  = 1024 * 1024
)

// finalScrapeTimeout bounds succeededUpdate's synchronous last-chance
// KATAMARAN_RESULT scrape so a wedged apiserver never holds the terminal
// status update.
const finalScrapeTimeout = 5 * time.Second

// tailProgressSeenCap bounds the marker dedup map in tailProgress: only
// markers within the reconnect backfill window can recur, so entries
// beyond the cap are dead weight on a multi-hour migration.
const tailProgressSeenCap = 1024

// scrapeTailLines/scrapeLimitBytes bound scrapeResultMarker's one-shot
// log fetch. Per-call copies (not shared pointers): concurrent scrapes
// (one succeededUpdate per terminal migration, run from poll
// goroutines) must not share *int64 pointees with the client, whose
// VersionedParams encoding is only documented to copy values out — a
// future client/fake that retains or writes the option struct would
// race every other scrape. The allocation is trivial next to the log
// fetch this backs.
const (
	scrapeTailLines  int64 = 200
	scrapeLimitBytes int64 = logScannerMaxBuf
)

func newFromClient(c kubernetes.Interface) *native {
	n := &native{
		client:    c,
		namespace: DefaultJobNamespace,
		ids:       newID,
		clock:     time.Now,
		inflight:  map[MigrationID]*nativeRun{},
	}
	n.podWaitTimeout.Store(int64(defaultPodWaitTimeout))
	return n
}

// SetPodWaitTimeout overrides the default timeout for waiting for migration
// Job pods to appear. Used by the controller flag / env var path. Values
// above MaxPodWaitTimeout are clamped to it: the mgr startup path already
// rejects them, so this is defense-in-depth for any other caller, keeping
// the operator-level default from exceeding the per-CR cap.
func SetPodWaitTimeout(o Orchestrator, d time.Duration) {
	if n, ok := o.(*native); ok && d > 0 {
		if d > MaxPodWaitTimeout {
			d = MaxPodWaitTimeout
		}
		n.podWaitTimeout.Store(int64(d))
	}
}

// maxDurationSeconds is the largest second count that fits in a time.Duration
// without overflowing int64 nanoseconds (math.MaxInt64 / 1e9, rounded down).
const maxDurationSeconds = int64(math.MaxInt64) / int64(time.Second)

// secondsAsDuration converts a Job's spec.activeDeadlineSeconds into a
// Duration, saturating instead of overflowing. The field is an int64 read back
// from the apiserver, so a Job carrying a deadline above maxDurationSeconds
// makes the bare multiplication wrap to a negative Duration. Every caller here
// compares an elapsed time against the result, and a negative bound makes that
// comparison true for any age, i.e. the Job looks expired the instant it is
// created. That is fail-open on a deadline check: a Job with a huge deadline
// would be treated as already reaped, so the in-flight guard would hand out a
// second migration ID for a pod whose first migration is still running.
// Saturating keeps a hostile value meaning "no realistic expiry", which is
// what an unbounded deadline means.
func secondsAsDuration(seconds int64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	if seconds > maxDurationSeconds {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(seconds) * time.Second
}

// cleanupContext derives a fresh, bounded deadline that ignores the parent's
// cancellation state but inherits its values, for compensating actions that
// must run after the operation they compensate was itself aborted by that
// cancellation. Same pattern as migration.cleanupCtx.
func cleanupContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), cleanupJobTimeout)
}

// Apply renders both Job manifests, submits them, and returns a fresh ID.
// Status polling starts immediately in a goroutine.
//
// Apply is idempotent on the source pod: a second call while the first
// migration for that pod is still running returns the in-flight migration's
// ID and creates nothing. Both Jobs drive a full storage sync and a QEMU
// handover against one live VM sharing one node-global destination sandbox,
// so a second set of Jobs for the same pod is a second destructive copy, not
// a redundant no-op.
//
// In ReplayCmdline mode the dest Job is held back until the source pod is
// up; the dest binary then scrapes the KATAMARAN_CMDLINE_B64 marker from
// the source pod log via the apiserver.
func (n *native) Apply(ctx context.Context, req Request) (MigrationID, error) {
	if err := Validate(req); err != nil {
		return "", err
	}

	id := n.ids()
	cmdlinePath := cmdlinePathFor(id)
	srcExtra := sourceExtraArgs(req)
	destExtra := buildExtraArgs(req)
	// staged collects the starting-phase updates emitted while the Jobs are
	// created below. They are flushed onto run.updates only after run is
	// registered, so an Apply error path still leaves no inflight entry and
	// no goroutines behind (the phase sequence stays submitted-first).
	var staged []StatusUpdate
	emitStarting := func(p StatusPhase) {
		staged = append(staged, StatusUpdate{ID: id, Phase: p, When: n.clockOrReal()})
	}
	if req.ReplayCmdline {
		// Source captures /proc/<qemu>/cmdline locally so it can compute
		// the KATAMARAN_CMDLINE_B64 marker on the way out. The dest then
		// scrapes that marker from the source pod log via apiserver:
		// stageThenStartDest patches `--replay-cmdline-from-pod
		// <ns>/<podname>` onto the dest job's command once the source pod
		// is up. No --replay-cmdline file flag here on the dest extra.
		srcExtra = strings.TrimSpace(srcExtra + " --emit-cmdline-to " + cmdlinePath)
	}
	srcJob, err := renderSourceJob(req, id, srcExtra)
	if err != nil {
		return "", fmt.Errorf("render source job: %w", err)
	}
	destJob, err := renderDestJob(req, id, destExtra)
	if err != nil {
		return "", fmt.Errorf("render dest job: %w", err)
	}

	if req.ReplayCmdline {
		// Source first: it has to capture and emit the cmdline before the
		// dest job can spawn QEMU with --replay-cmdline.
		joined, err := n.createUnlessInFlight(ctx, req, srcJob)
		if err != nil {
			return "", fmt.Errorf("create source job: %w", err)
		}
		if joined != "" {
			return n.joinInFlight(joined, req), nil
		}
		emitStarting(PhaseSrcStarting)
		slog.Info("Migration source job created; destination waits for cmdline replay", "migration_id", id, "source_job", srcJob.Name, "dest_job", destJob.Name, "namespace", n.namespace)
	} else if req.DestNode == "" {
		// Auto-select mode: create dest Job first (it has no nodeName and
		// will be scheduled by Kubernetes), wait for the pod to land on a
		// node, resolve DestIP from that node, then create the source Job
		// with the now-known DestIP.
		if joined, err := n.createUnlessInFlight(ctx, req, destJob); err != nil {
			return "", fmt.Errorf("create dest job: %w", err)
		} else if joined != "" {
			return n.joinInFlight(joined, req), nil
		}
		emitStarting(PhaseDestStarting)
		slog.Info("Auto-select: dest job created, waiting for scheduling", "migration_id", id, "dest_job", destJob.Name, "namespace", n.namespace)

		destNodeName, err := n.waitForDestNodeName(ctx, destJob.Name, req.PodWaitTimeoutSeconds)
		if err != nil {
			n.cleanupDestJob(ctx, destJob.Name, "scheduling wait failed")
			return "", fmt.Errorf("wait for dest pod scheduling: %w", err)
		}
		// NFC-equal names are the same node: destNodeName comes from the
		// apiserver (NFC) while SourceNode may be client-supplied NFD,
		// mirroring Validate's same-node rejection.
		if SameNode(req.SourceNode, destNodeName) {
			n.cleanupDestJob(ctx, destJob.Name, "same-node scheduling")
			return "", fmt.Errorf("dest pod scheduled on source node %s; cannot migrate to same node", destNodeName)
		}
		disc := &nativeDiscoverer{client: n.client}
		destIP, err := disc.LookupNodeInternalIP(ctx, destNodeName)
		if err != nil {
			n.cleanupDestJob(ctx, destJob.Name, "IP lookup failed")
			return "", fmt.Errorf("resolve dest node IP: %w", err)
		}
		req.DestNode = destNodeName
		req.DestIP = destIP
		slog.Info("Auto-select: dest pod scheduled", "migration_id", id, "dest_node", destNodeName, "dest_ip", destIP)

		// Re-render the source job now that we know DestIP. ReplayCmdline
		// takes the earlier branch, so no --emit-cmdline-to is needed here.
		srcJob, err = renderSourceJob(req, id, sourceExtraArgs(req))
		if err != nil {
			n.cleanupDestJob(ctx, destJob.Name, "source job re-render failed")
			return "", fmt.Errorf("re-render source job: %w", err)
		}
		if err := n.createSourceJob(ctx, srcJob, destJob.Name); err != nil {
			return "", err
		}
		emitStarting(PhaseSrcStarting)
		slog.Info("Auto-select: migration jobs created", "migration_id", id, "source_job", srcJob.Name, "dest_job", destJob.Name, "source_node", req.SourceNode, "dest_node", req.DestNode, "namespace", n.namespace)
	} else {
		// Dest first so the migrate-incoming listener is up before source connects.
		if joined, err := n.createUnlessInFlight(ctx, req, destJob); err != nil {
			return "", fmt.Errorf("create dest job: %w", err)
		} else if joined != "" {
			return n.joinInFlight(joined, req), nil
		}
		emitStarting(PhaseDestStarting)
		if err := n.createSourceJob(ctx, srcJob, destJob.Name); err != nil {
			return "", err
		}
		emitStarting(PhaseSrcStarting)
		slog.Info("Migration jobs created", "migration_id", id, "source_job", srcJob.Name, "dest_job", destJob.Name, "namespace", n.namespace)
	}

	n.startRun(id, srcJob.Name, destJob.Name, req, staged, destJob)
	return id, nil
}

// startRun registers a run and launches its status watchers. A run already
// registered under id is left alone, so a duplicate caller neither resets
// the live run nor starts a second set of watchers on its update channel.
// stageDestJob is nil on the join path: the staging goroutine belongs to
// whoever submitted the source Job, and a duplicate must not run it again.
func (n *native) startRun(id MigrationID, srcName, destName string, req Request, staged []StatusUpdate, stageDestJob *batchv1.Job) {
	// Claim the id before building the run: a duplicate call would otherwise
	// allocate a cancel context and an updates channel it then drops, and the
	// dropped cancel is a context nothing will ever release.
	n.mu.Lock()
	if _, exists := n.inflight[id]; exists {
		n.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(context.Background())
	run := &nativeRun{
		srcJob:                srcName,
		destJob:               destName,
		podWaitTimeoutSeconds: req.PodWaitTimeoutSeconds,
		updates:               make(chan StatusUpdate, 8),
		cancel:                cancel,
		finished:              make(chan struct{}),
	}
	n.inflight[id] = run
	n.mu.Unlock()

	run.ensureDispatcher()
	// Go through send, not bare sends on run.updates: sendMu is the
	// protocol closeUpdates relies on to close run.updates without a
	// concurrent send panicking on a closed channel. Bare sends here
	// raced it: a Stop/cancel closing the run between registration and
	// these lines made closeUpdates take sendMu and close the channel
	// while this goroutine was blocked on a full buffer or about to
	// send. send also aborts on finished instead of blocking.
	run.send(StatusUpdate{ID: id, Phase: PhaseSubmitted, When: n.clockOrReal()})
	for _, u := range staged {
		run.send(u)
	}

	if stageDestJob != nil && req.ReplayCmdline {
		// Stage cmdline + create dest job in a goroutine so Apply returns
		// promptly. Status updates flow through the same channel.
		go n.stageThenStartDest(runCtx, id, run, stageDestJob)
	}
	go n.poll(runCtx, id, run)
	go n.tailProgress(runCtx, id, run)
}

// stageThenStartDest resolves the source pod's name (so the dest binary
// can fetch the source's cmdline directly from its pod log) and submits
// the dest Job with --replay-cmdline-from-pod=<ns>/<podname> appended
// to its EXTRA_ARGS. The only synchronisation between source-job
// creation and dest-job creation is "wait for the source pod to exist".
func (n *native) stageThenStartDest(ctx context.Context, id MigrationID, run *nativeRun, destJob *batchv1.Job) {
	fail := func(err error) {
		defer run.cancel()
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		propagation := metav1.DeletePropagationBackground
		if cleanupErr := n.client.BatchV1().Jobs(n.namespace).Delete(cctx, run.srcJob, metav1.DeleteOptions{PropagationPolicy: &propagation}); cleanupErr != nil && !apierrors.IsNotFound(cleanupErr) {
			slog.Error("Failed to clean up source job after dest staging failure", "migration_id", id, "source_job", run.srcJob, "namespace", n.namespace, "error", cleanupErr)
			err = errors.Join(err, fmt.Errorf("clean up source job %s: %w", run.srcJob, cleanupErr))
		}
		run.send(StatusUpdate{ID: id, Phase: PhaseFailed, When: n.clockOrReal(), Error: err})
	}
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("stageThenStartDest panic", "migration_id", id, "panic", rec, "stack", string(debug.Stack()))
			// Stack rides the error too: StatusUpdate.Error reaches CR
			// status and dashboard logs in binaries without this log
			// line, where value-only would be undiagnosable.
			fail(fmt.Errorf("dest staging panic: %v\n%s", rec, debug.Stack()))
		}
	}()
	srcPod, err := n.firstSourcePod(ctx, run.srcJob, run.podWaitTimeoutSeconds)
	if err != nil {
		slog.Error("Cmdline replay failed: source pod not found", "migration_id", id, "source_job", run.srcJob, "namespace", n.namespace, "error", err)
		fail(fmt.Errorf("locate source pod: %w", err))
		return
	}
	run.resultMu.Lock()
	run.srcPodName = srcPod
	run.resultMu.Unlock()
	patched, err := injectReplayFromPod(destJob, PodRef{Namespace: n.namespace, Name: srcPod})
	if err != nil {
		slog.Error("Cmdline replay failed: patching dest job command", "migration_id", id, "dest_job", destJob.Name, "error", err)
		fail(fmt.Errorf("inject --replay-cmdline-from-pod: %w", err))
		return
	}
	created, err := n.createDestJobIfAbsent(ctx, patched)
	if err != nil {
		slog.Error("Cmdline replay destination job create failed", "migration_id", id, "dest_job", destJob.Name, "namespace", n.namespace, "error", err)
		fail(fmt.Errorf("create dest job: %w", err))
		return
	}
	if !created {
		// The dest Job was already there: this staging pass is a repeat of
		// work already done, so the migration continues against the running
		// Job rather than failing. Reporting failure here would delete the
		// source Job out from under a live migration.
		slog.Info("Destination job already present, resuming against it", "migration_id", id, "source_pod", srcPod, "dest_job", destJob.Name, "namespace", n.namespace)
	}
	run.send(StatusUpdate{ID: id, Phase: PhaseDestStarting, When: n.clockOrReal()})
	slog.Info("Replay-from-pod wired; destination job created", "migration_id", id, "source_pod", srcPod, "dest_job", destJob.Name, "namespace", n.namespace)
}

// injectReplayFromPod returns a copy of destJob with
// `--replay-cmdline-from-pod <ns>/<pod>` appended to the dest container's
// command. The render path doesn't know the source pod name (it's only
// resolved after the source Job creates its pod), so this final argv
// patch happens here.
func injectReplayFromPod(destJob *batchv1.Job, srcPod PodRef) (*batchv1.Job, error) {
	if destJob == nil || len(destJob.Spec.Template.Spec.Containers) == 0 {
		return nil, fmt.Errorf("dest job has no containers")
	}
	// Defense-in-depth: the ref is interpolated into a /bin/sh -c command
	// string, so both halves must pass the same DNS-1123 validation the
	// dest side applies when it later parses and URL-escapes the value.
	if !migcontract.ValidateDNSLabel(srcPod.Namespace) {
		return nil, fmt.Errorf("invalid source pod namespace %q: must be a DNS-1123 label", srcPod.Namespace)
	}
	if !migcontract.ValidateDNSSubdomain(srcPod.Name) {
		return nil, fmt.Errorf("invalid source pod name %q: must be a DNS-1123 subdomain", srcPod.Name)
	}
	out := destJob.DeepCopy()
	cs := out.Spec.Template.Spec.Containers
	for i := range cs {
		if cs[i].Name != "katamaran" {
			continue
		}
		// The dest job template invokes /bin/sh -c "<full command>"; the
		// last element of cs[i].Command is that command string. We append
		// the new flag to it so the dest binary's flag.Parse picks it
		// up alongside the existing --mode dest --qmp ... etc.
		if len(cs[i].Command) == 0 {
			return nil, fmt.Errorf("katamaran container has empty command")
		}
		last := len(cs[i].Command) - 1
		cs[i].Command[last] += fmt.Sprintf(" --replay-cmdline-from-pod %s/%s", srcPod.Namespace, srcPod.Name)
		return out, nil
	}
	return nil, fmt.Errorf("no katamaran container in dest job")
}

// send is the only supported way to publish a StatusUpdate. It takes
// sendMu for reading so closeUpdates cannot close run.updates underneath an
// in-flight send, and it aborts as soon as run.finished closes. Every
// producer (Apply, poll, tailProgress, stageThenStartDest) must go through
// it: a bare `run.updates <-` is not covered by the sendMu protocol, so a
// producer that blocked on a full buffer could keep poll from ever reaching
// its closeUpdates defer, pinning both goroutines and the inflight entry.
func (run *nativeRun) send(u StatusUpdate) {
	run.sendMu.RLock()
	defer run.sendMu.RUnlock()
	select {
	case <-run.finished:
		return
	default:
	}
	select {
	case <-run.finished:
	case run.updates <- u:
	}
}

func (run *nativeRun) closeUpdates() {
	run.closeOnce.Do(func() {
		close(run.finished)
		run.sendMu.Lock()
		defer run.sendMu.Unlock()
		close(run.updates)
	})
}

// ensureDispatcher starts the fan-out goroutine once.
func (run *nativeRun) ensureDispatcher() {
	run.dispOnce.Do(func() { go run.dispatch() })
}

// maxRunHistory caps nativeRun.history. tailProgress emits one
// PhaseTransferring update per KATAMARAN_PROGRESS marker (~every 2s)
// for the whole transfer, hours for large VMs. A late Watch only needs
// the phase sequence; replaying hundreds of identical transferring
// markers adds nothing and, uncapped, the slice grows for the life of
// the run. Keep the oldest submitted-phase update plus the newest
// maxRunHistory-1 updates: a late joiner still sees the sequence start
// and, because terminal updates are last (and at most a duplicate
// terminal follows), the terminal state. Shed entries are overwritten
// in place and the tail cleared, so the backing array neither grows
// nor retains shed StatusUpdates.
const maxRunHistory = 64

// dispatch is the single consumer of run.updates. It records every
// update in history and forwards it to each subscriber channel.
// A full subscriber drops that update only (never blocks producers
// or other subscribers); a late joiner replays history.
func (run *nativeRun) dispatch() {
	for u := range run.updates {
		run.dispatchMu.Lock()
		run.history = append(run.history, u)
		if len(run.history) > maxRunHistory {
			// Keep history[0] (submitted) and shift the newest
			// maxRunHistory-1 behind it, overwriting the shed
			// middle in place.
			keep := run.history[len(run.history)-(maxRunHistory-1):]
			copy(run.history[1:], keep)
			clear(run.history[maxRunHistory:])
			run.history = run.history[:maxRunHistory]
		}
		for ch := range run.subs {
			select {
			case ch <- u:
			default:
			}
		}
		run.dispatchMu.Unlock()
	}
	run.dispatchMu.Lock()
	run.dispDone = true
	for ch := range run.subs {
		close(ch)
	}
	run.subs = nil
	stops := run.subStops
	run.subStops = nil
	run.dispatchMu.Unlock()
	// Release every subscription's AfterFunc registration outside
	// dispatchMu: stop may block on an in-flight removal goroutine
	// that itself takes the lock.
	for _, stop := range stops {
		stop()
	}
}

// subscribe registers a Watch channel preloaded with recorded history.
// If dispatch already finished, the preloaded channel is closed. ctx
// bounds the subscription: when ctx ends (caller abandoned the watch
// before the run finished) the channel is removed from subs and
// closed, so a stopped-but-not-drained subscriber cannot pin its slot
// for the rest of the run, and consumers blocked in `for range` on it
// wake up instead of hanging until the run terminates. Dispatch never
// removes entries itself (a slow subscriber's channel simply fills and
// drops), so without this an abandoned Watch (caller cancelled and
// stopped reading) pinned its channel in run.subs — and every later
// update still tried to send on it — until the run terminated.
// Hours-long runs with repeated Watch reconnects accumulated one dead
// entry per abandoned watcher. A nil ctx subscribes until dispatch
// ends, as before.
func (run *nativeRun) subscribe(ctx context.Context) <-chan StatusUpdate {
	run.ensureDispatcher()
	// Buffer sized to the whole retained history: subscribe preloads
	// up to maxRunHistory entries, so a 16-slot buffer silently
	// truncated a late joiner's preload and could drop the terminal
	// update (closed channel, no terminal phase) whenever more than
	// 16 updates preceded it. The retained history is capped, so this
	// bound is exact, not a guess.
	ch := make(chan StatusUpdate, maxRunHistory)
	run.dispatchMu.Lock()
	for _, u := range run.history {
		select {
		case ch <- u:
		default:
		}
	}
	if run.dispDone {
		run.dispatchMu.Unlock()
		close(ch)
		return ch
	}
	if ctx != nil && ctx.Err() != nil {
		run.dispatchMu.Unlock()
		close(ch)
		return ch
	}
	if run.subs == nil {
		run.subs = map[chan StatusUpdate]struct{}{}
	}
	run.subs[ch] = struct{}{}
	run.dispatchMu.Unlock()
	if ctx != nil {
		// AfterFunc runs the removal in its own goroutine on
		// cancellation. Its stop is retained so the registration
		// releases when the subscription ends (unsubscribe or
		// dispatch finish) instead of pinning this run from the
		// caller's ctx until that ctx is cancelled.
		stop := context.AfterFunc(ctx, func() { run.unsubscribe(ch) })
		run.dispatchMu.Lock()
		if _, live := run.subs[ch]; live {
			if run.subStops == nil {
				run.subStops = map[chan StatusUpdate]func() bool{}
			}
			run.subStops[ch] = stop
			run.dispatchMu.Unlock()
		} else {
			// Dispatch finished (or an unsubscribe won) between the
			// registration above and this lock: ch is already closed
			// and removed, so release the just-made registration
			// instead of retaining it in a map nothing will drain.
			run.dispatchMu.Unlock()
			stop()
		}
	}
	return ch
}

// unsubscribe removes a subscription channel and closes it. The map
// lookup under dispatchMu decides ownership: whichever side deletes
// the entry closes the channel. Dispatch closes every remaining
// subscriber when it finishes, so an unsubscribe after that finds no
// entry and is a no-op (closing again would panic); a channel removed
// here is never closed by dispatch. Closing here is what wakes
// consumers blocked reading the channel when their context is
// cancelled (controller StatusTimeout, dashboard stop): without it
// they hang until the run ends even though they have abandoned the
// watch, matching the early-cancelled-ctx path in subscribe, which
// also returns a closed channel.
func (run *nativeRun) unsubscribe(ch chan StatusUpdate) {
	run.dispatchMu.Lock()
	if _, ok := run.subs[ch]; !ok {
		run.dispatchMu.Unlock()
		return // dispatch already closed it
	}
	delete(run.subs, ch)
	stop := run.subStops[ch]
	delete(run.subStops, ch)
	close(ch)
	run.dispatchMu.Unlock()
	// Release the AfterFunc registration outside dispatchMu (see
	// dispatch). When unsubscribe itself runs from that AfterFunc,
	// stop is a no-op: the function is already executing.
	if stop != nil {
		stop()
	}
}

// waitForJobPod polls until pick returns a non-empty value for any pod under
// jobName, then returns it. Shared backbone for firstSourcePod (returns the
// first pod name as soon as any pod appears) and waitForDestNodeName (returns
// the assigned node name once the dest pod is scheduled). desc shapes the
// timeout error and the retry-log message.
func (n *native) waitForJobPod(ctx context.Context, jobName, desc string, reqTimeout int, pick func(corev1.Pod) string) (string, error) {
	timeout := time.Duration(n.podWaitTimeout.Load())
	if reqTimeout > 0 {
		// Saturating conversion, not a bare multiplication: Validate caps
		// this at 3600s for Apply, but Resume never re-validates the Request
		// it rebuilds from the CR, and a value past ~9.2e9 would wrap the
		// Duration negative, expiring the context instantly (the same
		// failure secondsAsDuration guards against for Job deadlines).
		timeout = secondsAsDuration(int64(reqTimeout))
	}
	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var lastListErr error
	ticker := time.NewTicker(jobPollInterval)
	defer ticker.Stop()
	for {
		// Watch-cache read: this loop re-lists every 2s while waiting for a
		// pod to appear/schedule. A watch-cache lag of one tick is absorbed
		// by the retry, so quorum reads would only sustain pointless etcd
		// load (same rationale as poll's cacheRead).
		pods, err := n.client.CoreV1().Pods(n.namespace).List(deadline, metav1.ListOptions{
			LabelSelector:   "batch.kubernetes.io/job-name=" + jobName,
			ResourceVersion: "0",
			Limit:           jobPodPageSize,
		})
		if err == nil {
			for _, p := range pods.Items {
				if v := pick(p); v != "" {
					return v, nil
				}
			}
		} else if deadline.Err() == nil {
			lastListErr = err
			slog.Debug("waitForJobPod: list pods failed, will retry", "desc", desc, "job", jobName, "namespace", n.namespace, "error", err)
		}
		select {
		case <-deadline.Done():
			if lastListErr != nil {
				// Join so the operator can inspect both causes; lastListErr is
				// the only evidence of why the pod list kept failing.
				return "", fmt.Errorf("waiting for %s of job %s: %w", desc, jobName, errors.Join(deadline.Err(), lastListErr))
			}
			return "", fmt.Errorf("waiting for %s of job %s: %w", desc, jobName, deadline.Err())
		case <-ticker.C:
		}
	}
}

// waitForDestNodeName waits for the destination Job's pod to be scheduled
// (i.e. have a non-empty spec.nodeName) and returns the assigned node name.
// Used in auto-select mode to discover which node Kubernetes chose.
func (n *native) waitForDestNodeName(ctx context.Context, jobName string, reqTimeout int) (string, error) {
	return n.waitForJobPod(ctx, jobName, "dest pod scheduling", reqTimeout, func(p corev1.Pod) string {
		return p.Spec.NodeName
	})
}

// firstSourcePod waits for the source Job's pod to be created and returns
// its name. The timeout is determined by the per-request override
// (PodWaitTimeoutSeconds), falling back to the orchestrator-level default.
func (n *native) firstSourcePod(ctx context.Context, jobName string, reqTimeout int) (string, error) {
	return n.waitForJobPod(ctx, jobName, "source pod", reqTimeout, func(p corev1.Pod) string {
		return p.Name
	})
}

// Watch returns a dedicated channel of status updates for id. Each
// caller gets its own channel (fan-out in nativeRun.dispatch), so
// concurrent Watch callers each observe Submitted..terminal instead
// of splitting one stream between them. ErrUnknownID if the migration
// completed and was reaped before Watch was called.
func (n *native) Watch(ctx context.Context, id MigrationID) (<-chan StatusUpdate, error) {
	n.mu.Lock()
	run, ok := n.inflight[id]
	n.mu.Unlock()
	if !ok {
		return nil, ErrUnknownID
	}
	return run.subscribe(ctx), nil
}

// Resume re-runs the source-pod-resolution + dest-Job-creation step
// for an in-flight migration whose original goroutine was lost (e.g.
// the controller pod restarted between source-Job submission and the
// dest-Job submission). Returns (true, nil) when this call actually
// created the dest Job, (false, nil) when the dest Job already existed
// (idempotent: the recovery path can call Resume on every reconcile
// tick without inflating counters), or (false, err) when the source
// Job is missing or has no reachable pod.
//
// Used by the Migration CRD controller's recovery path: when reconcile
// finds a non-terminal CR with a source Job but no dest Job, it calls
// Resume to drive the staging forward instead of marking the migration
// failed.
func (n *native) Resume(ctx context.Context, id MigrationID, req Request) (bool, error) {
	if !req.ReplayCmdline {
		// Non-replay mode submits both Jobs in Apply itself; there's
		// nothing to resume. The recovery path only invokes Resume when
		// the dest Job is missing AND the source Job is present, which
		// only happens in ReplayCmdline mode.
		return false, nil
	}
	// Resume renders the dest Job from a Request rebuilt from the Migration
	// CR (via specToRequest), which never passed the full Validate that
	// Apply runs — and the rendered /bin/sh -c command interpolates CR
	// fields verbatim. Re-run the shell-safety subset that guards those
	// fields; the dispatch-derived fields Validate also demands
	// (SourceNode, DestIP) are legitimately absent on this path.
	if err := validateRequestShellArgs(req); err != nil {
		return false, fmt.Errorf("resume request: %w", err)
	}
	destName := DestJobName(id)
	if _, err := n.client.BatchV1().Jobs(n.namespace).Get(ctx, destName, metav1.GetOptions{}); err == nil {
		return false, nil // already created
	} else if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("get dest job %s: %w", destName, err)
	}
	srcName := SourceJobName(id)
	if _, err := n.client.BatchV1().Jobs(n.namespace).Get(ctx, srcName, metav1.GetOptions{}); err != nil {
		return false, fmt.Errorf("get source job %s: %w", srcName, err)
	}
	srcPod, err := n.firstSourcePod(ctx, srcName, req.PodWaitTimeoutSeconds)
	if err != nil {
		return false, fmt.Errorf("locate source pod: %w", err)
	}
	destJob, err := renderDestJob(req, id, buildExtraArgs(req))
	if err != nil {
		return false, fmt.Errorf("render dest job: %w", err)
	}
	patched, err := injectReplayFromPod(destJob, PodRef{Namespace: n.namespace, Name: srcPod})
	if err != nil {
		return false, fmt.Errorf("inject replay flag: %w", err)
	}
	if created, err := n.createDestJobIfAbsent(ctx, patched); err != nil {
		return false, err
	} else if !created {
		return false, nil
	}
	slog.Info("Resume: destination job created", "migration_id", id, "source_pod", srcPod, "dest_job", destJob.Name, "namespace", n.namespace)
	return true, nil
}

func (n *native) Stop(ctx context.Context, id MigrationID) error {
	if !wellFormedID(id) {
		return ErrUnknownID
	}
	n.mu.Lock()
	run := n.inflight[id]
	n.mu.Unlock()
	if run != nil {
		defer run.cancel()
	}
	prop := metav1.DeletePropagationBackground
	delOpts := metav1.DeleteOptions{PropagationPolicy: &prop}
	var errs []error
	for _, name := range []string{SourceJobName(id), DestJobName(id)} {
		if err := n.client.BatchV1().Jobs(n.namespace).Delete(ctx, name, delOpts); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("delete job %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// poll watches BOTH the source and destination Job statuses and emits
// StatusUpdate events. The migration is reported successful when the dest
// Job reaches Complete: the dest Job receives RAM, fires QEMU's RESUME
// event, and exits 0 only on a complete handover. The source Job's exit
// code is incidental: kata-shim frequently kills the source QEMU after
// migration completes (so the source binary's QMP polling errors out and
// the container exits non-zero) even though the migration itself succeeded.
//
// Outcome matrix:
//
//	dest=Complete          → PhaseSucceeded (regardless of source)
//	dest=Failed            → PhaseFailed
//	source=Failed && dest pending → wait up to sourceFailGrace (90s) for dest
//	source=Failed && dest still pending after grace → PhaseFailed
func (n *native) poll(ctx context.Context, id MigrationID, run *nativeRun) {
	defer run.cancel()
	defer func() {
		run.closeUpdates()
		n.mu.Lock()
		delete(n.inflight, id)
		n.mu.Unlock()
	}()
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("poll panic", "migration_id", id, "panic", rec, "stack", string(debug.Stack()))
		}
	}()
	const sourceFailGrace = 90 * time.Second // how long to wait for dest after source dies
	ticker := time.NewTicker(jobPollInterval)
	defer ticker.Stop()
	// Serve both Job GETs from the apiserver watch cache: unset
	// ResourceVersion makes every Get a quorum read against etcd, which at
	// 2 GETs per tick per migration sustains hours of pointless etcd load
	// for data that changes twice per migration. A tick of staleness is
	// irrelevant on a 2s polling loop with a 90s failure grace window.
	cacheRead := metav1.GetOptions{ResourceVersion: "0"}
	announcedTransferring := false
	var sourceFailedAt time.Time
	var destStatusErrors, srcStatusErrors int
	for {
		select {
		case <-ctx.Done():
			slog.Warn("Migration poll canceled", "migration_id", id, "source_job", run.srcJob, "dest_job", run.destJob, "error", ctx.Err())
			run.send(StatusUpdate{ID: id, Phase: PhaseFailed, When: n.clockOrReal(), Error: ctx.Err()})
			return
		case <-ticker.C:
			// Both Gets are watch-cache reads of independent objects; issuing
			// them concurrently halves the tick's apiserver round trips
			// instead of serializing two sequential Gets per tick for the
			// life of a migration.
			var srcJob, destJob *batchv1.Job
			var srcErr, destErr error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				srcJob, srcErr = n.client.BatchV1().Jobs(n.namespace).Get(ctx, run.srcJob, cacheRead)
			}()
			go func() {
				defer wg.Done()
				destJob, destErr = n.client.BatchV1().Jobs(n.namespace).Get(ctx, run.destJob, cacheRead)
			}()
			wg.Wait()

			// Dest=Complete → success, even if source failed.
			if destErr == nil {
				destStatusErrors = 0
				if cond, ok := LatestTerminalJobCondition(destJob); ok && cond.Type == batchv1.JobComplete {
					slog.Info("Migration destination job completed", "migration_id", id, "source_job", run.srcJob, "dest_job", run.destJob)
					run.send(n.succeededUpdate(ctx, id, run))
					return
				} else if ok && cond.Type == batchv1.JobFailed {
					attrs := []any{"migration_id", id, "source_job", run.srcJob, "dest_job", run.destJob}
					attrs = append(attrs, jobConditionAttrs(cond)...)
					slog.Error("Migration destination job failed", attrs...)
					run.send(StatusUpdate{ID: id, Phase: PhaseFailed, When: n.clockOrReal(), Error: jobFailedError("dest job failed", cond)})
					return
				}
			} else if !apierrors.IsNotFound(destErr) {
				destStatusErrors++
				logTransientJobStatusError("Migration destination job status unavailable", id, run.destJob, n.namespace, destErr, destStatusErrors)
			} else {
				destStatusErrors = 0
			}

			// Source job state.
			if srcErr != nil {
				if apierrors.IsNotFound(srcErr) {
					slog.Error("Migration source job disappeared", "migration_id", id, "source_job", run.srcJob, "dest_job", run.destJob)
					run.send(StatusUpdate{ID: id, Phase: PhaseFailed, When: n.clockOrReal(), Error: errors.New("source job disappeared")})
					return
				}
				srcStatusErrors++
				logTransientJobStatusError("Migration source job status unavailable", id, run.srcJob, n.namespace, srcErr, srcStatusErrors)
				continue
			}
			srcStatusErrors = 0
			if srcCond, ok := LatestTerminalJobCondition(srcJob); ok && srcCond.Type == batchv1.JobFailed {
				if sourceFailedAt.IsZero() {
					sourceFailedAt = n.clockOrReal()
					attrs := []any{"migration_id", id, "source_job", run.srcJob, "dest_job", run.destJob, "grace_ms", logging.DurationMS(sourceFailGrace)}
					attrs = append(attrs, jobConditionAttrs(srcCond)...)
					slog.Warn("Migration source job failed; waiting for destination grace window", attrs...)
				}
				if n.clockOrReal().Sub(sourceFailedAt) > sourceFailGrace {
					attrs := []any{"migration_id", id, "source_job", run.srcJob, "dest_job", run.destJob, "grace_ms", logging.DurationMS(sourceFailGrace)}
					attrs = append(attrs, jobConditionAttrs(srcCond)...)
					slog.Error("Migration source job failed and destination did not complete", attrs...)
					run.send(StatusUpdate{ID: id, Phase: PhaseFailed, When: n.clockOrReal(), Error: jobFailedError("source job failed and dest did not complete within grace window", srcCond)})
					return
				}
				continue // give dest time to land RESUME and exit 0
			}
			if !announcedTransferring && (srcJob.Status.Active > 0 || (srcJob.Status.Ready != nil && *srcJob.Status.Ready > 0)) {
				run.send(StatusUpdate{ID: id, Phase: PhaseTransferring, When: n.clockOrReal()})
				announcedTransferring = true
			}
		}
	}
}
