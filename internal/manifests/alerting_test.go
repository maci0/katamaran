package manifests

import (
	"github.com/maci0/katamaran/internal/testutil"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPrometheusRulesAlertOnEmittedSeries pins the alert side of the
// metric contract: every counter the daemons emit must be named by a
// PrometheusRule in deploy/monitoring.yaml, or it increments silently for
// the life of the deployment. katamaran_migrations_watch_lost_total was
// documented in the README as a blind-spot counter for years while no
// rule referenced it; this test is what stops the next such series from
// shipping alert-less. It reads the documented contract instead of
// walking expvar registrations because gauges (inflight, worker_busy,
// migrations_active) are intentionally dashboarded, not alerted, and
// because the factory's series are log-based with no endpoint: the
// contract lives in README.md and in the mgr debug registry, both of
// which must stay in step with monitoring.yaml.
func TestPrometheusRulesAlertOnEmittedSeries(t *testing.T) {
	root := testutil.RepoRoot(t)
	monitoring, err := os.ReadFile(filepath.Join(root, "deploy", "monitoring.yaml"))
	if err != nil {
		t.Fatalf("read deploy/monitoring.yaml: %v", err)
	}
	// Blind-spot counters: each records a failure mode no other signal
	// names, so an alert is the only way it pages. Keep this list to
	// counters only (increase() is meaningless on a gauge).
	series := []string{
		"katamaran_migrations_watch_lost_total",
		"katamaran_migrations_terminal_status_patch_exhausted_total",
		"katamaran_migrations_worker_panics_total",
		"dashboard_migration_watch_lost_total",
		"dashboard_migration_worker_panics_total",
		"katamaran_webhook_fail_open_total",
		// The by-reason split is named in the fail-open alert's
		// description as the first pivot (panic vs apiserver-side
		// decode/body failures); keep the alert mentioning it.
		"katamaran_webhook_fail_open_by_reason_total",
		// The webhook latency histogram's top bucket is the only signal
		// that admissions are approaching the apiserver's 5s timeout:
		// past the deadline the call fails open without incrementing
		// fail_open, so this rule must stay paired with the histogram.
		"katamaran_webhook_duration_ms_bucket_total",
		"dashboard_http_slow_requests_total",
		"dashboard_http_server_errors_total",
		"dashboard_readiness_failures_total",
		"dashboard_migration_apply_errors_total",
		// Emitted on every CSRF rejection; without a rule a proxy
		// rewriting Host/Origin silently breaks every dashboard form
		// submission while the counter climbs unseen.
		"dashboard_csrf_rejections_total",
	}
	for _, s := range series {
		if !strings.Contains(string(monitoring), s) {
			t.Errorf("deploy/monitoring.yaml has no alert on %s; the series increments silently", s)
		}
	}
	// The factory has no metrics endpoint; its alert reads the
	// factory_errors_total field of the periodic counters log line. The
	// aggregate counts RecordPanic recoveries (handler interceptor +
	// VMConfig poller) alongside watcher scan errors and queue-full
	// drops; the rule description must say so, or an operator pivots to
	// the watcher for a handler panic.
	if !strings.Contains(string(monitoring), "increase(factory_errors_total[") {
		t.Errorf("deploy/monitoring.yaml lost the factory_errors_total alert; update the log-based rule")
	}
	if !strings.Contains(string(monitoring), "panics_total") {
		t.Errorf("factory alert description does not mention panics_total; handler/poller panics would be misdirected to the watcher")
	}
	// katamaran_migrations_watch_lost_total is documented in README.md as
	// emitted by the controller; the alert above is its consumer. If the
	// README contract drifts from the rule, one of the two edits forgot
	// the other.
	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	if !strings.Contains(string(readme), "katamaran_migrations_watch_lost_total") {
		t.Errorf("README.md no longer documents katamaran_migrations_watch_lost_total; keep it in step with the alert")
	}
}
