package mgr

import (
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/maci0/katamaran/internal/controller"
	"github.com/maci0/katamaran/internal/logging"
	"k8s.io/client-go/kubernetes"
)

// readinessDependencyTimeout bounds the apiserver round-trip inside /readyz
// so a hung apiserver fails the probe instead of holding it open. It sits
// under the manifest's readinessProbe timeoutSeconds (3s) with room for the
// response write.
const readinessDependencyTimeout = 2 * time.Second

// serveDebug exposes /healthz, /readyz, and /metrics. /debug/vars (expvar)
// is added only when enableDebug is set: it dumps runtime memstats and
// every published counter as JSON, and the same endpoint on the dashboard
// stays behind --enable-debug. Failure to listen is fatal because
// Kubernetes uses these probes for liveness.
func ServeDebug(ctx context.Context, addr string, enableDebug bool, ready DependencyCheck, fail func(error)) {
	srv := &http.Server{
		Addr:              addr,
		Handler:           securityHeaders(DebugMux(ctx, enableDebug, ready)),
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    64 << 10, // same cap as the dashboard server; bounds header memory on the long-lived listener
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	if err := ServeHTTP(ctx, srv, srv.ListenAndServe); err != nil {
		fail(fmt.Errorf("debug server: %w", err))
	}
}

// DependencyCheck reports whether a dependency the controller needs is
// usable right now. A nil check means "no dependency to verify".
type DependencyCheck func(context.Context) error

// securityHeaders sets headers on handlers that otherwise emit none.
// The debug listener is plain HTTP on the pod network, so HSTS is
// omitted (it would be ignored or wrongly pinned if forwarded).
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// ReadinessFailuresTotal counts /readyz dependency failures on the mgr
// debug listener. The log line escalates via TransientLevel (Debug until
// the 10th consecutive failure), so without this counter a long apiserver
// outage is invisible in /metrics during exactly the window the pod is
// out of the webhook Service. Named to match the dashboard's
// dashboard_readiness_failures_total.
var ReadinessFailuresTotal = expvar.NewInt("katamaran_readiness_failures_total")

// jsonError writes the shared error envelope {"error": msg}. The mgr
// listeners serve no HTML, so every error they emit, including the mux
// fallback for an unknown path or wrong method, uses this shape matching
// the dashboard API envelope instead of net/http's default text/plain body.
func jsonError(w http.ResponseWriter, r *http.Request, msg string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// muxFallback answers requests no registered pattern matched: 405 with an
// Allow header when the path is known under another method, 404 otherwise.
// Go's ServeMux computes Allow for these cases, but its body is text/plain;
// an explicit catch-all keeps the envelope and 404/405 distinction identical
// across the mgr listeners and the dashboard API fallback.
func muxFallback(allowed map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if allow, ok := allowed[r.URL.Path]; ok {
			w.Header().Set("Allow", allow)
			jsonError(w, r, fmt.Sprintf("Method %s not allowed", r.Method), http.StatusMethodNotAllowed)
			return
		}
		jsonError(w, r, "Not found", http.StatusNotFound)
	}
}

func DebugMux(ctx context.Context, enableDebug bool, ready DependencyCheck) *http.ServeMux {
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
			jsonError(w, r, "shutting down", http.StatusServiceUnavailable)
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
				jsonError(w, r, "dependency unavailable", http.StatusServiceUnavailable)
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
	mux.HandleFunc("GET /metrics", ServePrometheusMetrics)
	mux.HandleFunc("/", muxFallback(debugMuxAllowedMethods(enableDebug)))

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

const httpShutdownTimeout = 15 * time.Second

// apiServerReachable returns a readiness dependency check backed by the
// apiserver's own /readyz endpoint. The controller cannot reconcile or serve
// admission without a reachable apiserver, so reporting ready while it is
// down puts a pod in the webhook Service's endpoints that answers every
// request with an error. GET (not HEAD) because the apiserver answers
// /readyz with a body whose verb differs by version.
func APIServerReachable(kube kubernetes.Interface) DependencyCheck {
	if kube == nil {
		return nil
	}
	rest := kube.Discovery().RESTClient()
	if rest == nil {
		return nil
	}
	return func(ctx context.Context) error {
		return rest.Get().AbsPath("/readyz").Do(ctx).Error()
	}
}

func ServeHTTP(ctx context.Context, srv *http.Server, serve func() error) error {
	done := make(chan error, 1)
	go func() { done <- serve() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)
	if err != nil {
		err = errors.Join(err, srv.Close())
	}
	if serveErr := <-done; !errors.Is(serveErr, http.ErrServerClosed) {
		err = errors.Join(err, serveErr)
	}
	return err
}

// ServePrometheusMetrics writes controller expvar counters in Prometheus
// text-exposition format without adding a metrics dependency.
func ServePrometheusMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	type metricSpec struct {
		help, kind string
	}
	specs := map[string]metricSpec{
		"katamaran_migrations_dispatched_total":                      {"Migrations the controller has dispatched (Apply succeeded).", "counter"},
		"katamaran_migrations_succeeded_total":                       {"Migrations that reached PhaseSucceeded.", "counter"},
		"katamaran_migrations_failed_total":                          {"Migrations that reached PhaseFailed.", "counter"},
		"katamaran_migrations_recovered_total":                       {"Migrations the controller resumed observing after a restart.", "counter"},
		"katamaran_migrations_resumed_total":                         {"Migrations whose dest Job was (re-)created via Orchestrator.Resume during restart recovery.", "counter"},
		"katamaran_migrations_deleted_total":                         {"Migration CRs the controller cleaned up via finalizer.", "counter"},
		"katamaran_migrations_inflight":                              {"Migrations currently in a non-terminal phase.", "gauge"},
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
	expvar.Do(func(kv expvar.KeyValue) {
		spec, ok := specs[kv.Key]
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

	WriteProgressMetrics(w, controller.MigrationProgressSnapshot())
}

// promLabelValue quotes a Prometheus label value using only the escapes
// the text parser accepts (\\, \" and \n). Go %q also emits \xNN for
// control/invalid bytes, which the parser rejects, failing the scrape.
func promLabelValue(v string) string {
	v = strings.ToValidUTF8(v, "�")
	r := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n")
	return "\"" + r.Replace(v) + "\""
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
		fmt.Fprintf(w, "%s{%s=%s} %s\n", name, labelName, promLabelValue(kv.Key), kv.Value.String())
	})
}

func WriteProgressMetrics(w io.Writer, snap map[string]controller.MigrationProgressEntry) {
	if len(snap) == 0 {
		return
	}
	ids := slices.Sorted(maps.Keys(snap))
	emitIntGauge := func(name, help string, get func(controller.MigrationProgressEntry) int64) {
		fmt.Fprintf(w, "# HELP %s %s\n", name, help)
		fmt.Fprintf(w, "# TYPE %s gauge\n", name)
		for _, id := range ids {
			fmt.Fprintf(w, "%s{migration_id=%s} %d\n", name, promLabelValue(id), get(snap[id]))
		}
	}
	emitIntGauge("katamaran_migration_ram_transferred_bytes", "RAM bytes transferred so far.",
		func(e controller.MigrationProgressEntry) int64 { return e.RAMTransferred })
	emitIntGauge("katamaran_migration_ram_total_bytes", "Total RAM bytes to transfer.",
		func(e controller.MigrationProgressEntry) int64 { return e.RAMTotal })
	fmt.Fprint(w, "# HELP katamaran_migration_phase Current migration phase.\n")
	fmt.Fprint(w, "# TYPE katamaran_migration_phase gauge\n")
	for _, id := range ids {
		fmt.Fprintf(w, "katamaran_migration_phase{migration_id=%s,phase=%s} 1\n", promLabelValue(id), promLabelValue(snap[id].Phase))
	}
	emitIntGauge("katamaran_migration_downtime_ms", "Actual VM pause duration in milliseconds.",
		func(e controller.MigrationProgressEntry) int64 { return e.DowntimeMS })
	emitIntGauge("katamaran_migration_applied_downtime_ms", "Configured downtime limit in milliseconds.",
		func(e controller.MigrationProgressEntry) int64 { return e.AppliedDowntimeMS })
	emitIntGauge("katamaran_migration_rtt_ms", "Measured round-trip time in milliseconds.",
		func(e controller.MigrationProgressEntry) int64 { return e.RTTMS })
}

func ValidListenAddr(addr string) bool {
	// Trim so a value padded by a manifest generator validates and the
	// caller stores the trimmed form: a padded address SplitHostPort
	// rejects outright, while validating trimmed but storing raw would
	// hand net.Listen a host:port it cannot parse. Callers must store
	// strings.TrimSpace(addr) once this returns true (both daemon
	// entrypoints do), matching the --leader-namespace trim in
	// katamaran-mgr and the callers' other validated flags (leader
	// namespace, factory socket): a padded value must not validate and
	// then fail in net.Listen with a lookup error naming neither flag
	// nor value.
	addr = strings.TrimSpace(addr)
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return false
	}
	_, err = net.LookupPort("tcp", port)
	return err == nil
}
