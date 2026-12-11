package mgr

import (
	"context"
	"expvar"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maci0/katamaran/internal/httpserve"
	"github.com/maci0/katamaran/internal/logging"
	"k8s.io/client-go/kubernetes"
)

// readinessDependencyTimeout bounds the apiserver round-trip inside /readyz
// so a hung apiserver fails the probe instead of holding it open. It sits
// under the manifest's readinessProbe timeoutSeconds (3s) with room for the
// response write.
const readinessDependencyTimeout = 2 * time.Second

// ProgressEntry is one per-migration progress sample rendered as
// Prometheus gauges by WriteProgressMetrics. It mirrors the fields
// internal/controller tracks per migration (see MigrationProgressEntry
// there); cmd/katamaran-mgr adapts controller.MigrationProgressSnapshot
// to ProgressSnapshot at wiring time, so this transport package stays
// off internal/controller — same seam AdmissionDecider uses for the
// webhook surface.
type ProgressEntry struct {
	Phase             string
	RAMTransferred    int64
	RAMTotal          int64
	DowntimeMS        int64
	AppliedDowntimeMS int64
	RTTMS             int64
}

// ProgressSnapshot returns the current per-migration progress samples.
// A nil snapshot renders no per-migration series.
type ProgressSnapshot func() map[string]ProgressEntry

// readinessCacheTTL memoizes the last successful dependency check:
// kubelet beats /readyz every periodSeconds (10s in deploy/manager.yaml),
// and a manual curl in the same window would otherwise each pay another
// apiserver round trip. Half a probe period, mirroring the dashboard's
// readyzCacheTTL; failures are never cached, so an outage surfaces on
// the next probe.
const readinessCacheTTL = 5 * time.Second

// ServeDebug exposes /healthz, /readyz, and /metrics. /debug/vars (expvar)
// is added only when enableDebug is set: it dumps runtime memstats and
// every published counter as JSON, and the same endpoint on the dashboard
// stays behind --enable-debug. Failure to listen is fatal because
// Kubernetes uses these probes for liveness.
func ServeDebug(ctx context.Context, addr string, enableDebug bool, ready DependencyCheck, progress ProgressSnapshot, fail func(error)) {
	srv := &http.Server{
		Addr:              addr,
		Handler:           httpserve.PlainHeaders(DebugMuxWithProgress(ctx, enableDebug, ready, progress)),
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    64 << 10, // same cap as the dashboard server; bounds header memory on the long-lived listener
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	if err := httpserve.Serve(ctx, srv, srv.ListenAndServe, httpserve.DefaultShutdownTimeout, nil); err != nil {
		fail(fmt.Errorf("debug server: %w", err))
	}
}

// DependencyCheck reports whether a dependency the controller needs is
// usable right now. A nil check means "no dependency to verify".
type DependencyCheck func(context.Context) error

// ReadinessFailuresTotal counts /readyz dependency failures on the mgr
// debug listener. The log line escalates via TransientLevel (Debug until
// the 10th consecutive failure), so without this counter a long apiserver
// outage is invisible in /metrics during exactly the window the pod is
// out of the webhook Service. Named to match the dashboard's
// dashboard_readiness_failures_total.
var ReadinessFailuresTotal = expvar.NewInt("katamaran_readiness_failures_total")

// DebugMux returns the health, readiness, and metrics handlers ServeDebug
// serves, without per-migration progress series. Production wiring uses
// DebugMuxWithProgress (via ServeDebug) and passes the controller's
// progress snapshot in.
func DebugMux(ctx context.Context, enableDebug bool, ready DependencyCheck) *http.ServeMux {
	return DebugMuxWithProgress(ctx, enableDebug, ready, nil)
}

// DebugMuxWithProgress is DebugMux plus the per-migration progress
// gauges on /metrics, sourced from progress (nil = no such series).
func DebugMuxWithProgress(ctx context.Context, enableDebug bool, ready DependencyCheck, progress ProgressSnapshot) *http.ServeMux {
	mux := http.NewServeMux()
	// Probes arrive concurrently, so the escalation counter is atomic.
	var consecutiveReadinessFailures atomic.Int64
	plainOK := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body + "\n"))
		}
	}
	mux.HandleFunc("GET /healthz", plainOK("ok"))
	// /readyz is the dependency-aware probe: it reports not-ready once the
	// process is draining or the apiserver is unreachable, so the pod leaves
	// the webhook Service's endpoints instead of serving admission traffic it
	// cannot act on. /healthz stays dependency-free on purpose: an apiserver
	// outage must not restart the controller.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if ctx.Err() != nil {
			httpserve.JSONError(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		if ready != nil {
			checkCtx, cancel := context.WithTimeout(r.Context(), readinessDependencyTimeout)
			defer cancel()
			if err := ready(checkCtx); err != nil {
				// The probe beats every 10s per replica, so a long apiserver
				// outage would otherwise log a warning continuously. Escalate
				// on the consecutive-failure count instead.
				n := int(consecutiveReadinessFailures.Add(1))
				ReadinessFailuresTotal.Add(1)
				slog.Log(r.Context(), logging.TransientLevel(n),
					"Readiness check failed: dependency unavailable",
					"consecutive_failures", n,
					"error", err)
				httpserve.JSONError(w, "dependency unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		consecutiveReadinessFailures.Store(0)
		plainOK("ready")(w, r)
	})
	if enableDebug {
		// Runtime internals (memstats plus every published counter) with no
		// authentication. Off by default; /metrics carries the same counters
		// in Prometheus text without the runtime dump.
		mux.Handle("GET /debug/vars", expvar.Handler())
	}
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) { ServePrometheusMetrics(w, r, progress) })
	mux.HandleFunc("/", httpserve.MuxFallback(debugMuxAllowedMethods(enableDebug)))

	return mux
}

// debugMuxAllowedMethods maps each DebugMux path to its Allow value,
// mirroring dashboard.apiAllowedMethods: a GET pattern also serves HEAD.
func debugMuxAllowedMethods(enableDebug bool) map[string]string {
	allowed := map[string]string{
		"/healthz": "GET, HEAD",
		"/readyz":  "GET, HEAD",
		"/metrics": "GET, HEAD",
	}
	if enableDebug {
		allowed["/debug/vars"] = "GET, HEAD"
	}
	return allowed
}

// APIServerReachable returns a readiness dependency check backed by the
// apiserver's own /readyz endpoint. The controller cannot reconcile or serve
// admission without a reachable apiserver, so reporting ready while it is
// down puts a pod in the webhook Service's endpoints that answers every
// request with an error. GET (not HEAD) because the apiserver answers
// /readyz with a body whose verb differs by version.
//
// A successful check is memoized for readinessCacheTTL (see there): kubelet
// plus a manual curl in the same window need not each pay an apiserver
// round trip. Failures are never cached, so an outage is reported on the
// next probe. The check is the per-mux singleton DebugMux serves, so the
// cache state lives in this closure, not in globals.
func APIServerReachable(kube kubernetes.Interface) DependencyCheck {
	return apiServerReachable(kube, time.Now)
}

// apiServerReachable is APIServerReachable on an injected clock: the
// memoized-success stamp reads clock() so a test can cross the TTL
// without sleeping it. Nil clock falls back to time.Now.
func apiServerReachable(kube kubernetes.Interface, clock func() time.Time) DependencyCheck {
	if kube == nil {
		return nil
	}
	rest := kube.Discovery().RESTClient()
	if rest == nil {
		return nil
	}
	if clock == nil {
		clock = time.Now
	}
	var mu sync.Mutex
	var okAt time.Time
	return func(ctx context.Context) error {
		mu.Lock()
		cached := !okAt.IsZero() && clock().Sub(okAt) < readinessCacheTTL
		mu.Unlock()
		if cached {
			return nil
		}
		if err := rest.Get().AbsPath("/readyz").Do(ctx).Error(); err != nil {
			return err
		}
		mu.Lock()
		okAt = clock()
		mu.Unlock()
		return nil
	}
}

type metricSpec struct {
	help, kind string
}

// prometheusMetricSpecs is the static help/kind table for
// ServePrometheusMetrics, hoisted to package level: Prometheus scrapes
// /metrics on an interval for the process's life, and rebuilding this
// 20-entry map per scrape was pure allocation churn on that cadence.
// The table is read-only after init.
var prometheusMetricSpecs = map[string]metricSpec{
	"katamaran_migrations_dispatched_total":                      {"Migrations the controller has dispatched (Apply succeeded).", "counter"},
	"katamaran_migrations_succeeded_total":                       {"Migrations that reached PhaseSucceeded.", "counter"},
	"katamaran_migrations_failed_total":                          {"Migrations that reached PhaseFailed.", "counter"},
	"katamaran_migrations_recovered_total":                       {"Migrations the controller resumed observing after a restart.", "counter"},
	"katamaran_migrations_resumed_total":                         {"Migrations whose dest Job was (re-)created via Orchestrator.Resume during restart recovery.", "counter"},
	"katamaran_migrations_deleted_total":                         {"Migration CRs the controller cleaned up via finalizer.", "counter"},
	"katamaran_migrations_inflight":                              {"Dispatch/recover goroutines currently running (capacity 32).", "gauge"},
	"katamaran_migrations_reconcile_errors_total":                {"Reconcile loop errors observed since startup.", "counter"},
	"katamaran_migrations_status_patch_errors_total":             {"Migration status subresource patch failures observed since startup.", "counter"},
	"katamaran_migrations_terminal_status_patch_exhausted_total": {"Terminal phase writes that exhausted their retry budget, leaving the Migration CR in a non-terminal phase.", "counter"},
	"katamaran_migrations_watch_lost_total":                      {"Watch channels that closed before reaching a terminal phase.", "counter"},
	"katamaran_migrations_worker_panics_total":                   {"Recovered panics in dispatch/recover goroutines.", "counter"},
	"katamaran_migrations_worker_busy":                           {"Dispatch/recover worker slots currently occupied (capacity 32).", "gauge"},
	"katamaran_migrations_worker_saturated_total":                {"Reconciles skipped because all dispatch/recover worker slots were occupied.", "counter"},
	"katamaran_migrations_duration_ms_total":                     {"Sum of completed migration durations in milliseconds (dispatch-timed outcomes).", "counter"},
	"katamaran_webhook_admissions_total":                         {"Admission webhook requests handled.", "counter"},
	"katamaran_webhook_denied_total":                             {"Pod creations denied by the admission webhook.", "counter"},
	"katamaran_readiness_failures_total":                         {"Readiness checks that failed because the apiserver dependency was unavailable.", "counter"},
	"katamaran_webhook_fail_open_total":                          {"Admission webhook requests that failed internally and fell through to allow (failurePolicy=Ignore).", "counter"},
	"katamaran_webhook_duration_ms_total":                        {"Sum of observed admission webhook request durations in milliseconds.", "counter"},
}

// ServePrometheusMetrics writes controller expvar counters in Prometheus
// text-exposition format without adding a metrics dependency.
func ServePrometheusMetrics(w http.ResponseWriter, _ *http.Request, progress ...ProgressSnapshot) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	expvar.Do(func(kv expvar.KeyValue) {
		spec, ok := prometheusMetricSpecs[kv.Key]
		if !ok {
			return
		}
		raw := kv.Value.String()
		fmt.Fprintf(w, "# HELP %s %s\n", kv.Key, spec.help)
		fmt.Fprintf(w, "# TYPE %s %s\n", kv.Key, spec.kind)
		fmt.Fprintf(w, "%s %s\n", kv.Key, raw)
	})

	writeLabeledExpvarMap(w, "katamaran_webhook_duration_ms_bucket_total", "Admission webhook request duration bucket counts.", "bucket", "katamaran_webhook_duration_ms_buckets")
	writeLabeledExpvarMap(w, "katamaran_migrations_duration_ms_bucket_total", "Completed migration duration bucket counts.", "bucket", "katamaran_migrations_duration_ms_buckets")
	writeLabeledExpvarMap(w, "katamaran_migrations_results_total", "Completed migrations by outcome.", "outcome", "katamaran_migrations_results_by_outcome")
	writeLabeledExpvarMap(w, "katamaran_webhook_fail_open_by_reason_total", "Admission webhook fail-opens by reason (panic, content_type, read_body, body_too_large, decode_review, no_request, decode_pod).", "reason", "katamaran_webhook_fail_open_by_reason")

	if len(progress) > 0 && progress[0] != nil {
		WriteProgressMetrics(w, progress[0]())
	}
}

// writeLabeledExpvarMap renders one expvar.Map as a labeled Prometheus
// counter family. Series with no recorded keys emit nothing (an empty
// family with only HELP/TYPE is still valid exposition).
func writeLabeledExpvarMap(w io.Writer, name, help, labelName, expvarName string) {
	v := expvar.Get(expvarName)
	m, ok := v.(*expvar.Map)
	if !ok {
		return
	}
	fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	fmt.Fprintf(w, "# TYPE %s counter\n", name)
	m.Do(func(kv expvar.KeyValue) {
		fmt.Fprintf(w, "%s{%s=%s} %s\n", name, labelName, httpserve.PromLabelValue(kv.Key), kv.Value.String())
	})
}

// WriteProgressMetrics writes per-migration progress gauges in Prometheus text format. An empty snapshot writes nothing.
func WriteProgressMetrics(w io.Writer, snap map[string]ProgressEntry) {
	if len(snap) == 0 {
		return
	}
	ids := slices.Sorted(maps.Keys(snap))
	emitIntGauge := func(name, help string, get func(ProgressEntry) int64) {
		fmt.Fprintf(w, "# HELP %s %s\n", name, help)
		fmt.Fprintf(w, "# TYPE %s gauge\n", name)
		for _, id := range ids {
			fmt.Fprintf(w, "%s{migration_id=%s} %d\n", name, httpserve.PromLabelValue(id), get(snap[id]))
		}
	}
	emitIntGauge("katamaran_migration_ram_transferred_bytes", "RAM bytes transferred so far.",
		func(e ProgressEntry) int64 { return e.RAMTransferred })
	emitIntGauge("katamaran_migration_ram_total_bytes", "Total RAM bytes to transfer.",
		func(e ProgressEntry) int64 { return e.RAMTotal })
	fmt.Fprint(w, "# HELP katamaran_migration_phase Current migration phase.\n")
	fmt.Fprint(w, "# TYPE katamaran_migration_phase gauge\n")
	for _, id := range ids {
		fmt.Fprintf(w, "katamaran_migration_phase{migration_id=%s,phase=%s} 1\n", httpserve.PromLabelValue(id), httpserve.PromLabelValue(snap[id].Phase))
	}
	emitIntGauge("katamaran_migration_downtime_ms", "Actual VM pause duration in milliseconds.",
		func(e ProgressEntry) int64 { return e.DowntimeMS })
	emitIntGauge("katamaran_migration_applied_downtime_ms", "Configured downtime limit in milliseconds.",
		func(e ProgressEntry) int64 { return e.AppliedDowntimeMS })
	emitIntGauge("katamaran_migration_rtt_ms", "Measured round-trip time in milliseconds.",
		func(e ProgressEntry) int64 { return e.RTTMS })
}
