// katamaran-mgr is a minimal Kubernetes controller for the Migration CRD
// (katamaran.io/v1alpha1). It runs in-cluster, polls Migration
// resources, and submits each Pending migration to the embedded orchestrator
// (Native in normal cluster deployments). Status is patched back to the CR.
//
// Active replica is selected via Lease-based leader election so a
// Deployment scaled past 1 stays consistent (only the leader reconciles).
//
// Observability: a small HTTP server exposes /healthz, /readyz, and
// /metrics for controller counters and per-migration progress gauges.
// /debug/vars (expvar JSON, including runtime memstats) is added only
// with --enable-debug. /healthz is dependency-free and backs the liveness and
// startup probes; /readyz additionally requires a reachable apiserver and
// backs the readiness probe.
//
// Deployment: config/crd/migration.yaml holds the CRD; deploy/manager.yaml
// holds the ServiceAccount + ClusterRole + ClusterRoleBinding granting access
// to Migration CRs and status, Jobs, pod/node discovery, pods/log, and
// coordination.k8s.io/leases for leader election, plus the controller
// Deployment and the validating webhook configuration.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/clispec"
	"github.com/maci0/katamaran/internal/controller"
	"github.com/maci0/katamaran/internal/httpserve"
	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/mgr"
	"github.com/maci0/katamaran/internal/orchestrator"
	"github.com/maci0/katamaran/internal/signalctx"
)

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `katamaran-mgr: Kubernetes controller for the Migration CRD (katamaran.io/v1alpha1)

Usage:
  katamaran-mgr [flags]
  katamaran-mgr schema [command]
  katamaran-mgr version
  katamaran-mgr --version
  katamaran-mgr --help

Flags:
  --kubeconfig string             Optional path to kubeconfig (out-of-cluster only)
  --addr string                   HTTP listen address for /healthz, /readyz, /metrics (default ":8081")
  --enable-debug                  Also serve /debug/vars (expvar JSON including runtime memstats)
  --leader-namespace string       Namespace holding the leader-election Lease (default "kube-system")
  --leader-name string            Lease object name for leader election (default "katamaran-mgr")
  --disable-leader-election       Run reconciler without leader election (single-replica development only)
  --pod-wait-timeout duration     How long to wait for migration Job pods to appear (default 60s,
                                  must be >0 and at most 1h; KATAMARAN_POD_WAIT_TIMEOUT env overrides
                                  the default but loses to an explicitly set flag; per-CR
                                  spec.podWaitTimeoutSeconds wins over all, capped likewise)
  --webhook-addr string           HTTPS listen address for the validating admission webhook (default ":9443")
  --webhook-service string        Name of the Kubernetes Service the apiserver dials to reach the webhook,
                                  used as TLS SAN (default "katamaran-mgr-webhook")
  --webhook-namespace string      Namespace of the webhook Service, used as TLS SAN (default "kube-system")
  --disable-webhook               Skip starting the validating admission webhook (development only)
  --log-format string             Log output format: 'text' or 'json' (default "json")
  --log-level string              Log level: 'debug', 'info', 'warn'/'warning', or 'error' (default "info")

Other:
  -o, --output FMT                Output format: auto, text, or json [default: auto]; also -oFMT and --output=FMT. auto stays text on a pipe
  -v, --version                   Show version and exit
  -h, --help                      Show this help and exit

Exit codes:
  0   Clean shutdown (signal received, leader released)
  1   Runtime error (Kubernetes connection lost, reconciler failure)
  2   Argument or configuration error

Environment variables:
  KATAMARAN_MIGRATION_IMAGE    Required trusted image for migration Jobs; spec.image must match exactly
  KATAMARAN_POD_WAIT_TIMEOUT   Overrides the --pod-wait-timeout default; an explicitly set
                               flag wins (Go duration, e.g. 90s or 5m; surrounding
                               whitespace is ignored and a whitespace-only value counts
                               as unset; an invalid, non-positive, or over-1h value exits 2
                               rather than falling back to the default; per-CR
                               spec.podWaitTimeoutSeconds wins over both)

Examples:
  # Run in-cluster with leader election (default)
  katamaran-mgr

  # Local development against a kubeconfig, no leader election
  katamaran-mgr --kubeconfig ~/.kube/config --disable-leader-election --log-format text

  # Custom probe/metrics listen address
  katamaran-mgr --addr 0.0.0.0:9091
`)
}

func specDoc() clispec.Doc {
	return clispec.New("katamaran-mgr", buildinfo.Version, "Kubernetes controller for the Migration CRD.", []clispec.Command{{
		Name:        "serve",
		Bare:        true,
		Description: "Reconcile Migration resources. Invoked as katamaran-mgr with no subcommand; the word serve is accepted as a no-op prefix. A retry is not safe.",
		Effects:     "non_idempotent",
		OutputKind:  "opaque",
		MediaType:   "text/plain",
	}}, clispec.Errors())
}

// gateDoc is specDoc plus the value-flag names derived from a FlagSet
// mirroring the flags the binary parses, so Gate's --output scan never
// mistakes a flag value for the output flag.
func gateDoc() clispec.Doc {
	fs := flag.NewFlagSet("katamaran-mgr", flag.ContinueOnError)
	fs.String("kubeconfig", "", "")
	fs.String("addr", "", "")
	fs.Bool("enable-debug", false, "")
	fs.String("leader-namespace", "", "")
	fs.String("leader-name", "", "")
	fs.Bool("disable-leader-election", false, "")
	fs.Duration("pod-wait-timeout", 0, "")
	fs.String("webhook-addr", "", "")
	fs.String("webhook-service", "", "")
	fs.String("webhook-namespace", "", "")
	fs.Bool("disable-webhook", false, "")
	fs.String("log-format", "", "")
	fs.String("log-level", "", "")
	var common buildinfo.CommonFlags
	common.Register(fs)
	doc := specDoc()
	doc.ValueFlags = clispec.ValueFlags(fs)
	return doc
}

var cliOutputMode = "auto"

func exitCLI(code int) {
	clispec.Finish(os.Stderr, cliOutputMode, code)
	os.Exit(code)
}

func main() {
	mode, args, code, handled := clispec.Gate(os.Args[1:], os.Stdout, os.Stderr, "katamaran-mgr", buildinfo.Version, gateDoc(), printUsage)
	cliOutputMode = mode
	if handled {
		exitCLI(code)
	}
	fs := flag.NewFlagSet("katamaran-mgr", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	kubeconfig := fs.String("kubeconfig", "", "Optional path to kubeconfig (out-of-cluster only)")
	addr := fs.String("addr", ":8081", "HTTP listen address for /healthz, /readyz, /metrics")
	enableDebug := fs.Bool("enable-debug", false, "Also serve /debug/vars (expvar JSON including runtime memstats)")
	leaderNamespace := fs.String("leader-namespace", "kube-system", "Namespace holding the leader-election Lease")
	leaderName := fs.String("leader-name", "katamaran-mgr", "Lease object name for leader election")
	skipLeaderElect := fs.Bool("disable-leader-election", false, "Run reconciler without leader election (single-replica development only)")
	podWaitTimeout := fs.Duration("pod-wait-timeout", 60*time.Second, "How long to wait for migration Job pods to appear")
	webhookAddr := fs.String("webhook-addr", ":9443", "HTTPS listen address for the validating admission webhook (TLS, in-process self-signed cert)")
	webhookService := fs.String("webhook-service", "katamaran-mgr-webhook", "Name of the Kubernetes Service the apiserver dials to reach the webhook (used as TLS SAN)")
	webhookNamespace := fs.String("webhook-namespace", "kube-system", "Namespace of the webhook Service (used as TLS SAN)")
	disableWebhook := fs.Bool("disable-webhook", false, "Skip starting the validating webhook (development only)")
	logFormat := fs.String("log-format", "json", "Log output format: 'text' or 'json'")
	logLevel := fs.String("log-level", "info", "Log level: 'debug', 'info', 'warn'/'warning', or 'error'")
	var common buildinfo.CommonFlags
	common.Register(fs)
	fs.Usage = func() { printUsage(os.Stderr) }
	if err := fs.Parse(args); err != nil {
		exitCLI(2)
	}
	common.Format = mode
	if code, handled := common.Act(fs, "katamaran-mgr", os.Stdout, os.Stderr, printUsage); handled {
		exitCLI(code)
	}
	// Trim and store trimmed before validating, matching --leader-namespace
	// below: ValidListenAddr trims too, but the values stored here are the
	// ones the HTTP servers listen on, so a padded value validated trimmed
	// but stored raw would make the listener fail on a value startup
	// appeared to accept.
	*addr = strings.TrimSpace(*addr)
	if !httpserve.ValidListenAddr(*addr) {
		fmt.Fprintf(os.Stderr, "Error: invalid --addr %q (expected host:port, for example :8081 or 0.0.0.0:8081)\n\n", *addr)
		printUsage(os.Stderr)
		exitCLI(2)
	}
	if !*disableWebhook {
		*webhookAddr = strings.TrimSpace(*webhookAddr)
	}
	if !*disableWebhook && !httpserve.ValidListenAddr(*webhookAddr) {
		fmt.Fprintf(os.Stderr, "Error: invalid --webhook-addr %q (expected host:port, for example :9443 or 0.0.0.0:9443)\n\n", *webhookAddr)
		printUsage(os.Stderr)
		exitCLI(2)
	}
	if *podWaitTimeout <= 0 {
		fmt.Fprintf(os.Stderr, "Error: --pod-wait-timeout must be greater than 0, got %s\n\n", *podWaitTimeout)
		printUsage(os.Stderr)
		exitCLI(2)
	}
	if !*skipLeaderElect {
		// Trim before validating and assigning: the values become the
		// Lease's namespace/name, so a padded value must be stored trimmed
		// or the apiserver rejects a name the flag appeared to accept.
		// DNS validation matches the webhook-service/namespace checks
		// below: a namespace is a DNS1123 label and a Lease name a DNS1123
		// subdomain, and an invalid one can never be created.
		*leaderNamespace = strings.TrimSpace(*leaderNamespace)
		if errs := validation.IsDNS1123Label(*leaderNamespace); len(errs) > 0 {
			fmt.Fprintf(os.Stderr, "Error: invalid --leader-namespace %q: %s\n\n", *leaderNamespace, strings.Join(errs, "; "))
			printUsage(os.Stderr)
			exitCLI(2)
		}
		*leaderName = strings.TrimSpace(*leaderName)
		if errs := validation.IsDNS1123Subdomain(*leaderName); len(errs) > 0 {
			fmt.Fprintf(os.Stderr, "Error: invalid --leader-name %q: %s\n\n", *leaderName, strings.Join(errs, "; "))
			printUsage(os.Stderr)
			exitCLI(2)
		}
	}
	// --webhook-service / --webhook-namespace become the TLS SANs the
	// apiserver checks against the webhook Service. An empty or
	// non-DNS value can never match a real Service name, so admission
	// fails later (and, under failurePolicy=Ignore, fails open) instead
	// of refusing to start. Validate here, alongside the other flags,
	// when the webhook is actually used.
	if !*disableWebhook {
		// Trim and store trimmed, matching --leader-namespace above: the
		// values become the webhook cert's TLS SANs, so a padded value
		// validated trimmed but stored raw mints SANs no Service can
		// match and admission fails open under failurePolicy=Ignore.
		*webhookService = strings.TrimSpace(*webhookService)
		if errs := validation.IsDNS1123Label(*webhookService); len(errs) > 0 {
			fmt.Fprintf(os.Stderr, "Error: invalid --webhook-service %q: %s\n\n", *webhookService, strings.Join(errs, "; "))
			printUsage(os.Stderr)
			exitCLI(2)
		}
		*webhookNamespace = strings.TrimSpace(*webhookNamespace)
		if errs := validation.IsDNS1123Label(*webhookNamespace); len(errs) > 0 {
			fmt.Fprintf(os.Stderr, "Error: invalid --webhook-namespace %q: %s\n\n", *webhookNamespace, strings.Join(errs, "; "))
			printUsage(os.Stderr)
			exitCLI(2)
		}
	}

	*logFormat = logging.AsciiLower(*logFormat)
	*logLevel = logging.AsciiLower(*logLevel)

	if err := logging.SetupLogger(os.Stderr, *logFormat, *logLevel, "katamaran-mgr"); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n\n", err)
		printUsage(os.Stderr)
		exitCLI(2)
	}

	// Trim before the empty check: a whitespace-only value passes the
	// character allowlist below, then can never match a real spec.image,
	// so every Migration fails at reconcile instead of the process
	// refusing to start.
	allowedImage := strings.TrimSpace(os.Getenv("KATAMARAN_MIGRATION_IMAGE"))
	if allowedImage == "" {
		fmt.Fprintln(os.Stderr, "Error: KATAMARAN_MIGRATION_IMAGE is required; set it to a trusted migration image")
		printUsage(os.Stderr)
		exitCLI(2)
	}
	if err := orchestrator.ValidateSafeArgValue("KATAMARAN_MIGRATION_IMAGE", allowedImage); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n\n", err)
		printUsage(os.Stderr)
		exitCLI(2)
	}

	// Resolved before any Kubernetes client is built so a malformed value
	// fails at startup with the rest of the configuration errors, rather
	// than after a successful apiserver connection.
	resolvedPodWait, err := resolvePodWaitTimeout(fs, *podWaitTimeout)
	if err == nil {
		err = validatePodWaitTimeout(resolvedPodWait)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n\n", err)
		printUsage(os.Stderr)
		exitCLI(2)
	}
	*podWaitTimeout = resolvedPodWait

	cfg, err := orchestrator.LoadRESTConfig(*kubeconfig)
	if err != nil {
		fail(err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		fail(fmt.Errorf("dynamic client: %w", err))
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		fail(fmt.Errorf("kubernetes client: %w", err))
	}

	orch, err := orchestrator.New(*kubeconfig)
	if err != nil {
		fail(fmt.Errorf("orchestrator unavailable: %w", err))
	}
	orchestrator.SetPodWaitTimeout(orch, *podWaitTimeout)
	slog.Info("Effective pod wait timeout", "pod_wait_timeout", *podWaitTimeout)

	disc, derr := orchestrator.NewDiscoverer(*kubeconfig)
	if derr != nil {
		slog.Warn("Discoverer unavailable, controller will not resolve SourceNode/DestIP", "error", derr)
	}

	rec := controller.NewReconciler(dyn, kube, orch, disc)
	rec.AllowedImage = allowedImage

	ctx, stop := signalctx.Notify()
	defer stop()

	var servers sync.WaitGroup
	defer func() {
		stop()
		servers.Wait()
	}()
	// mgr stays off internal/controller: this wiring adapts the
	// controller's progress snapshot to mgr.ProgressSnapshot.
	servers.Go(func() { mgr.ServeDebug(ctx, *addr, *enableDebug, mgr.APIServerReachable(kube), progressSnapshot, fail) })
	// Cert is generated per-process. The serving cert is used by
	// serveWebhook below; the matching CA bundle is patched onto
	// the ValidatingWebhookConfiguration only by the leader (see
	// OnStartedLeading callback). Followers serve TLS too (in case
	// the Service routes to them during handoff) but their cert
	// isn't trusted by the apiserver: failurePolicy=Ignore keeps
	// the cluster usable in that gap.
	var webhookCABundle []byte
	if !*disableWebhook {
		cert, caBundle, err := mgr.GenerateWebhookCert(*webhookService, *webhookNamespace)
		if err != nil {
			fail(fmt.Errorf("generate webhook cert: %w", err))
		}
		webhookCABundle = caBundle
		servers.Go(func() {
			// A dead admission listener is not self-healing, and with
			// failurePolicy=Ignore the apiserver silently allows every Pod
			// create that can no longer be denied. No probe covers :9443 and
			// webhook_fail_open_total never moves, so exit and let the kubelet
			// restart rather than run ready with a blind webhook.
			if err := mgr.ServeWebhook(ctx, *webhookAddr, cert, rec); err != nil {
				fail(fmt.Errorf("webhook server: %w", err))
			}
		})
	}

	slog.Info("katamaran-mgr starting", "version", buildinfo.Version, "poll_interval", rec.PollInterval, "addr", *addr, "webhook_addr", *webhookAddr, "leader_election", !*skipLeaderElect)

	if *skipLeaderElect {
		runReconciler(ctx, rec)
		return
	}

	identity, err := os.Hostname()
	if err != nil || identity == "" {
		// The lease identity must be unique per replica. A shared fallback
		// would make two replicas each believe they still hold the lease
		// (client-go compares holderIdentity to its own), so both would
		// reconcile concurrently. Fail fast instead.
		fail(fmt.Errorf("determine leader-election identity via os.Hostname: %v", err))
	}
	lock := &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{
			Name:      *leaderName,
			Namespace: *leaderNamespace,
		},
		Client: kube.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{
			Identity: identity,
		},
	}
	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock:            lock,
		LeaseDuration:   15 * time.Second,
		RenewDeadline:   10 * time.Second,
		RetryPeriod:     2 * time.Second,
		ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leaderCtx context.Context) {
				slog.Info("Acquired leader lease", "identity", identity, "lease", *leaderNamespace+"/"+*leaderName)
				// Mark this pod as leader so the webhook Service routes
				// admission traffic only here. Without this, a non-leader
				// replica answers from an empty pendingAdoption registry
				// and silently lets RS replacements through.
				setLeaderLabel(leaderCtx, kube, *leaderNamespace, identity, true)
				defer setLeaderLabel(context.Background(), kube, *leaderNamespace, identity, false)
				// Patch the webhook config's caBundle with THIS leader's
				// cert so apiserver trusts the TLS handshake against the
				// Service endpoint (which routes only to us). Doing this
				// from a follower would publish a cert the Service-routed
				// leader doesn't present: silent admission failure under
				// failurePolicy=Ignore.
				if webhookCABundle != nil {
					if err := mgr.PatchWebhookConfigCABundle(leaderCtx, kube, mgr.WebhookConfigName, webhookCABundle); err != nil {
						slog.Warn("Leader caBundle patch failed (admission may silently allow)", "error", err)
					}
				}
				runReconciler(leaderCtx, rec)
			},
			OnStoppedLeading: func() {
				slog.Info("Lost leader lease, exiting")
				setLeaderLabel(context.Background(), kube, *leaderNamespace, identity, false)
			},
			OnNewLeader: func(id string) {
				if id != identity {
					slog.Info("Observed leader", "identity", id)
				}
			},
		},
	})
	slog.Info("katamaran-mgr shutting down")
}

// resolvePodWaitTimeout applies the documented precedence: an explicit
// --pod-wait-timeout flag wins over KATAMARAN_POD_WAIT_TIMEOUT, which wins
// over the flag's own default. The explicit-flag check is what keeps the env
// var from clobbering a flag the operator set on purpose.
//
// A malformed or non-positive env value is an error, not a warning: left
// unvalidated it silently runs on the 60s default, and a pod-wait budget too
// short for the environment fails later as a migration that times out waiting
// for its Job pod, with the real cause in a log line nobody is reading.
func resolvePodWaitTimeout(fs *flag.FlagSet, flagValue time.Duration) (time.Duration, error) {
	setByFlag := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "pod-wait-timeout" {
			setByFlag = true
		}
	})
	// Trim so a value padded by a manifest generator parses, and so a
	// whitespace-only value counts as unset rather than as a malformed
	// duration that exits the process.
	env := strings.TrimSpace(os.Getenv("KATAMARAN_POD_WAIT_TIMEOUT"))
	if env == "" {
		return flagValue, nil
	}
	if setByFlag {
		slog.Debug("Ignoring KATAMARAN_POD_WAIT_TIMEOUT; --pod-wait-timeout was set explicitly",
			"flag", flagValue.String(), "env", env)
		return flagValue, nil
	}
	d, err := time.ParseDuration(env)
	if err != nil {
		return 0, fmt.Errorf("invalid KATAMARAN_POD_WAIT_TIMEOUT %q (expected a Go duration such as 90s or 5m): %w", env, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("KATAMARAN_POD_WAIT_TIMEOUT must be greater than 0, got %s", d)
	}
	if d > orchestrator.MaxPodWaitTimeout {
		return 0, fmt.Errorf("KATAMARAN_POD_WAIT_TIMEOUT %s exceeds maximum %s (same cap as spec.podWaitTimeoutSeconds)", d, orchestrator.MaxPodWaitTimeout)
	}
	return d, nil
}

// validatePodWaitTimeout caps the flag value at the same bound
// resolvePodWaitTimeout applies to the env value. Without it the operator
// could set --pod-wait-timeout 100000h (when no env is set) and park every
// migration for days waiting for a Job pod that will never appear, even
// though the per-CR surface rejects the equivalent seconds value.
func validatePodWaitTimeout(d time.Duration) error {
	if d <= 0 {
		return fmt.Errorf("--pod-wait-timeout must be greater than 0, got %s", d)
	}
	if d > orchestrator.MaxPodWaitTimeout {
		return fmt.Errorf("--pod-wait-timeout %s exceeds maximum %s (same cap as spec.podWaitTimeoutSeconds)", d, orchestrator.MaxPodWaitTimeout)
	}
	return nil
}

// progressSnapshot adapts controller.MigrationProgressSnapshot to the
// mgr transport's ProgressSnapshot seam, keeping internal/mgr free of
// an internal/controller import.
func progressSnapshot() map[string]mgr.ProgressEntry {
	snap := controller.MigrationProgressSnapshot()
	out := make(map[string]mgr.ProgressEntry, len(snap))
	for id, e := range snap {
		out[id] = mgr.ProgressEntry{
			Phase:             e.Phase,
			RAMTransferred:    e.RAMTransferred,
			RAMTotal:          e.RAMTotal,
			DowntimeMS:        e.DowntimeMS,
			AppliedDowntimeMS: e.AppliedDowntimeMS,
			RTTMS:             e.RTTMS,
		}
	}
	return out
}

func runReconciler(ctx context.Context, rec *controller.Reconciler) {
	if err := rec.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fail(err)
	}
}

// setLeaderLabel patches the running pod's metadata.labels to add or
// remove `katamaran.io/leader=true`. The webhook Service selector
// includes this label, so endpoints flip atomically with leader
// election. Best-effort: log + continue on failure (the worst case is
// the Service routes to a pod that returns Unavailable to admission,
// which falls through failurePolicy=Ignore, same as if the webhook
// were down).
//
// podName must equal the running pod's metadata.name. The mgr's lease
// identity is os.Hostname(), which Kubernetes sets equal to the pod
// name by default, and that's what callers pass here.
func setLeaderLabel(ctx context.Context, kube kubernetes.Interface, namespace, podName string, leader bool) {
	if podName == "" || namespace == "" {
		return
	}
	patchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var patch string
	if leader {
		patch = `{"metadata":{"labels":{"katamaran.io/leader":"true"}}}`
	} else {
		patch = `{"metadata":{"labels":{"katamaran.io/leader":null}}}`
	}
	if _, err := kube.CoreV1().Pods(namespace).Patch(patchCtx, podName, ktypes.MergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
		slog.Warn("Failed to update leader label on own pod", "pod", namespace+"/"+podName, "leader", leader, "error", err)
		return
	}
	slog.Info("Updated leader label", "pod", namespace+"/"+podName, "leader", leader)
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	exitCLI(1)
}
