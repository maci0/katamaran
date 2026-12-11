package dashboard

import (
	"bufio"
	"expvar"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/migcontract"
)

// Metric names are declared once and used both to register the expvar and
// to write the Prometheus exposition. A literal repeated in both places can
// drift apart silently: expvar.Int still answers under the registered name
// while the scrape publishes the other one.
const (
	metricHTTPRequests          = "dashboard_http_requests_total"
	metricHTTPServerErrors      = "dashboard_http_server_errors_total"
	metricHTTPSlowRequests      = "dashboard_http_slow_requests_total"
	metricHTTPRequestDurationMS = "dashboard_http_request_duration_ms_total"
	metricReadinessFailures     = "dashboard_readiness_failures_total"
	metricCSRFRejections        = "dashboard_csrf_rejections_total"

	metricMigrationsActive      = "dashboard_migrations_active"
	metricMigrationApplyErrors  = "dashboard_migration_apply_errors_total"
	metricMigrationDurationMS   = "dashboard_migration_duration_ms_total"
	metricMigrationWatchErrors  = "dashboard_migration_watch_errors_total"
	metricMigrationWatchLost    = "dashboard_migration_watch_lost_total"
	metricMigrationWorkerPanics = "dashboard_migration_worker_panics_total"
)

var (
	dashboardHTTPRequestsTotal          = expvar.NewInt(metricHTTPRequests)
	dashboardHTTPServerErrorsTotal      = expvar.NewInt(metricHTTPServerErrors)
	dashboardHTTPSlowRequestsTotal      = expvar.NewInt(metricHTTPSlowRequests)
	dashboardHTTPRequestDurationMSTotal = expvar.NewInt(metricHTTPRequestDurationMS)
	dashboardHTTPResponsesByStatusClass = expvar.NewMap("dashboard_http_responses_by_status_class")
	dashboardHTTPRequestDurationBuckets = expvar.NewMap("dashboard_http_request_duration_ms_buckets")
	dashboardReadinessFailuresTotal     = expvar.NewInt(metricReadinessFailures)
	dashboardCSRFRejectionsTotal        = expvar.NewInt(metricCSRFRejections)

	dashboardMigrationsActive           = expvar.NewInt(metricMigrationsActive)
	dashboardMigrationApplyErrorsTotal  = expvar.NewInt(metricMigrationApplyErrors)
	dashboardMigrationDurationMSTotal   = expvar.NewInt(metricMigrationDurationMS)
	dashboardMigrationDurationMSBuckets = expvar.NewMap("dashboard_migration_duration_ms_buckets")
	dashboardMigrationResultsByOutcome  = expvar.NewMap("dashboard_migration_results_by_outcome")
	dashboardMigrationWatchErrorsTotal  = expvar.NewInt(metricMigrationWatchErrors)
	dashboardMigrationWatchLostTotal    = expvar.NewInt(metricMigrationWatchLost)
	dashboardMigrationWorkerPanicsTotal = expvar.NewInt(metricMigrationWorkerPanics)
)

func recordHTTPRequest(status int, duration time.Duration) {
	// A negative duration (clock step between the two Sub stamps,
	// injected replay clock) must not subtract from the monotonic ms sum
	// or drop into a sub-zero bucket: every sibling record*Duration
	// clamps before Add.
	if duration < 0 {
		duration = 0
	}
	dashboardHTTPRequestsTotal.Add(1)
	dashboardHTTPResponsesByStatusClass.Add(statusClass(status), 1)
	dashboardHTTPRequestDurationMSTotal.Add(duration.Milliseconds())
	dashboardHTTPRequestDurationBuckets.Add(durationBucket(duration), 1)
	if status >= 500 {
		dashboardHTTPServerErrorsTotal.Add(1)
	}
	if duration >= slowRequestThreshold {
		dashboardHTTPSlowRequestsTotal.Add(1)
	}
}

func isObservabilityPath(path string) bool {
	switch path {
	case "/healthz", "/readyz", "/metrics", "/debug/vars":
		return true
	default:
		return strings.HasPrefix(path, "/debug/pprof/")
	}
}

func statusClass(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "2xx"
	case status >= 300 && status < 400:
		return "3xx"
	case status >= 400 && status < 500:
		return "4xx"
	case status >= 500 && status < 600:
		return "5xx"
	default:
		return "other"
	}
}

// durationBucket labels a request by how long it took. The last two labels
// name slowRequestThreshold itself rather than a hardcoded 5s, so a change to
// the threshold cannot leave the histogram labelling buckets the bound no
// longer uses.
func durationBucket(duration time.Duration) string {
	switch {
	case duration < 100*time.Millisecond:
		return "lt_100ms"
	case duration < 500*time.Millisecond:
		return "lt_500ms"
	case duration < time.Second:
		return "lt_1s"
	case duration < slowRequestThreshold:
		return "lt_" + bucketBoundLabel(slowRequestThreshold)
	default:
		return "gte_" + bucketBoundLabel(slowRequestThreshold)
	}
}

// wholeSeconds rounds a duration to the nearest second. Truncation made the
// status badge read "0s" for the entire first second of a migration and the
// uptime field report one second for a process up 1.9s. A negative duration
// (a clock step between the two stamps) reports 0 rather than rounding away
// from zero into a spurious second.
func wholeSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	// Split before adding the half-second rounding term: d+time.Second/2
	// wraps negative for d within 500ms of MaxInt64, yielding a negative
	// "uptime" instead of the saturated maximum.
	secs := int64(d / time.Second)
	if d%time.Second >= time.Second/2 {
		secs++
	}
	return secs
}

// bucketBoundLabel renders a bucket boundary as the Prometheus label
// fragment used in durationBucket ("5s", "1500ms").
func bucketBoundLabel(d time.Duration) string {
	if d%time.Second == 0 {
		return strconv.FormatInt(int64(d/time.Second), 10) + "s"
	}
	if d%time.Millisecond == 0 {
		return strconv.FormatInt(d.Milliseconds(), 10) + "ms"
	}
	// Sub-millisecond boundaries: Milliseconds() truncates (500us -> "0ms"),
	// so a bucket bound below 1ms would be labelled identically to 0.
	return strconv.FormatInt(int64(d), 10) + "ns"
}

// recordMigrationDuration records the wall-clock duration of a completed
// migration into the duration counter and histogram-style buckets, and
// increments the per-outcome result counter ("success" or "error").
func recordMigrationDuration(duration time.Duration, outcome string) {
	// A negative duration (clock step between stamps) must not subtract
	// from the persisted ms total: expvar sums are monotonic counters, so
	// Add(-5) permanently understates every later average derived from it.
	if duration < 0 {
		duration = 0
	}
	dashboardMigrationDurationMSTotal.Add(duration.Milliseconds())
	dashboardMigrationDurationMSBuckets.Add(migrationDurationBucket(duration), 1)
	if outcome != "" {
		dashboardMigrationResultsByOutcome.Add(outcome, 1)
	}
}

func migrationDurationBucket(d time.Duration) string {
	return migcontract.MigrationDurationBucket(d)
}

func serveDashboardMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	// Buffer the many small Fprintf writes into one syscall per scrape.
	bw := bufio.NewWriter(w)
	defer func() {
		if err := bw.Flush(); err != nil {
			slog.Warn("metrics scrape flush failed", "error", err, "request_id", requestIDFromContext(r.Context()))
		}
	}()

	writePromMetric(bw, metricHTTPRequests, "Dashboard HTTP requests served, excluding health and metrics endpoints.", "counter", dashboardHTTPRequestsTotal.String())
	writePromMetric(bw, metricHTTPServerErrors, "Dashboard HTTP responses with status code >= 500.", "counter", dashboardHTTPServerErrorsTotal.String())
	writePromMetric(bw, metricHTTPSlowRequests, "Dashboard HTTP requests slower than the configured slow request threshold.", "counter", dashboardHTTPSlowRequestsTotal.String())
	writePromMetric(bw, metricHTTPRequestDurationMS, "Sum of observed dashboard HTTP request durations in milliseconds.", "counter", dashboardHTTPRequestDurationMSTotal.String())
	writePromMapMetric(bw, "dashboard_http_responses_total", "Dashboard HTTP responses by status class.", "status_class", dashboardHTTPResponsesByStatusClass)
	writePromMapMetric(bw, "dashboard_http_request_duration_ms_bucket_total", "Dashboard HTTP request duration bucket counts.", "bucket", dashboardHTTPRequestDurationBuckets)
	writePromMetric(bw, metricReadinessFailures, "Dashboard readiness checks that failed because the orchestrator was unavailable.", "counter", dashboardReadinessFailuresTotal.String())
	writePromMetric(bw, metricCSRFRejections, "Dashboard requests rejected by the CSRF middleware (cross-origin/cross-site state-changing requests).", "counter", dashboardCSRFRejectionsTotal.String())
	writePromMetric(bw, metricMigrationsActive, "Dashboard migrations currently running.", "gauge", dashboardMigrationsActive.String())
	writePromMetric(bw, metricMigrationApplyErrors, "Dashboard migration submissions rejected by the orchestrator Apply call.", "counter", dashboardMigrationApplyErrorsTotal.String())
	writePromMetric(bw, metricMigrationDurationMS, "Sum of completed dashboard migration durations in milliseconds.", "counter", dashboardMigrationDurationMSTotal.String())
	writePromMapMetric(bw, "dashboard_migration_duration_ms_bucket_total", "Completed dashboard migration duration bucket counts.", "bucket", dashboardMigrationDurationMSBuckets)
	writePromMapMetric(bw, "dashboard_migration_results_total", "Completed dashboard migrations by outcome.", "outcome", dashboardMigrationResultsByOutcome)
	writePromMetric(bw, metricMigrationWatchErrors, "Dashboard migrations where opening the orchestrator watch stream failed.", "counter", dashboardMigrationWatchErrorsTotal.String())
	writePromMetric(bw, metricMigrationWatchLost, "Dashboard migrations whose watch stream closed before a terminal status.", "counter", dashboardMigrationWatchLostTotal.String())
	writePromMetric(bw, metricMigrationWorkerPanics, "Recovered panics in the dashboard migration worker goroutine.", "counter", dashboardMigrationWorkerPanicsTotal.String())
}

func writePromMetric(w io.Writer, name, help, kind, value string) {
	fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	fmt.Fprintf(w, "# TYPE %s %s\n", name, kind)
	fmt.Fprintf(w, "%s %s\n", name, value)
}

func writePromMapMetric(w io.Writer, name, help, labelName string, m *expvar.Map) {
	fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	fmt.Fprintf(w, "# TYPE %s counter\n", name)
	m.Do(func(kv expvar.KeyValue) {
		fmt.Fprintf(w, "%s{%s=%s} %s\n", name, labelName, promLabelValue(kv.Key), kv.Value.String())
	})
}

// promLabelValue quotes a Prometheus label value. Go's %q is not a
// substitute: it emits \xNN escapes for control and invalid bytes
// (e.g. a CR-writer-controlled migration id "a\x01b" or invalid
// UTF-8 "bad\xff"), and the Prometheus text parser accepts only
// \\, \" and \n, rejecting the whole scrape on such a line. Sanitize
// invalid UTF-8 to U+FFFD first so the exposition stays valid UTF-8.
func promLabelValue(v string) string {
	v = strings.ToValidUTF8(v, "�")
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + r.Replace(v) + `"`
}

// expvarApp is the App the published counter gauges read from. The gauges
// dereference it on every scrape instead of closing over an App, so a later
// Run() with a fresh App rebinds them without republishing.
var expvarApp atomic.Pointer[App]

// expvarPublishMu serialises the check-then-publish in publishExpvars:
// expvar.Publish panics on a duplicate name, so two concurrent Run()
// calls racing past the Get check would panic the second. The gauges
// also nil-check the loaded App: a scrape landing before any publish
// must answer 0, not dereference nil.
var expvarPublishMu sync.Mutex

// publishExpvars wires the dashboard's runtime counters into the
// process-wide expvar registry. Run() can be invoked more than once per
// process (the test suite does) and expvar.Publish panics on duplicate
// registration, so the gauges are published once and every call rebinds
// expvarApp to the live App.
func publishExpvars(app *App) {
	expvarPublishMu.Lock()
	defer expvarPublishMu.Unlock()
	expvarApp.Store(app)
	if v, ok := expvar.Get("version").(*expvar.String); ok {
		v.Set(buildinfo.Version)
	} else {
		expvar.NewString("version").Set(buildinfo.Version)
	}
	if expvar.Get("migrations_started") != nil {
		return
	}
	gauge := func(pick func(s, ok, f int64) int64) expvar.Func {
		return func() any {
			cur := expvarApp.Load()
			if cur == nil {
				return int64(0)
			}
			s, ok, f := cur.counterSnapshot()
			return pick(s, ok, f)
		}
	}
	expvar.Publish("migrations_started", gauge(func(s, _, _ int64) int64 { return s }))
	expvar.Publish("migrations_succeeded", gauge(func(_, ok, _ int64) int64 { return ok }))
	expvar.Publish("migrations_failed", gauge(func(_, _, f int64) int64 { return f }))
}
