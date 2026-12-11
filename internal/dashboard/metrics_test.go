package dashboard

import (
	"encoding/json"
	"expvar"
	"sync"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/migcontract"
)

// TestStatusClass pins the Prometheus status-class label at every class
// boundary. An off-by-one (e.g. 300 falling through to "other", or 5xx
// swallowing 600) silently splits one series into two and breaks dashboards.
func TestStatusClass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		want   string
	}{
		{0, "other"}, {99, "other"}, {100, "other"}, {199, "other"},
		{200, "2xx"}, {299, "2xx"},
		{300, "3xx"}, {399, "3xx"},
		{400, "4xx"}, {499, "4xx"},
		{500, "5xx"}, {599, "5xx"},
		{600, "other"}, {-1, "other"},
	} {
		if got := statusClass(tc.status); got != tc.want {
			t.Errorf("statusClass(%d) = %q, want %q", tc.status, got, tc.want)
		}
	}
}

// TestDurationBucket pins the HTTP duration histogram labels, including the
// slowRequestThreshold boundary the label names itself.
func TestDurationBucket(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "lt_100ms"},
		{99 * time.Millisecond, "lt_100ms"},
		{100 * time.Millisecond, "lt_500ms"},
		{499 * time.Millisecond, "lt_500ms"},
		{500 * time.Millisecond, "lt_1s"},
		{999 * time.Millisecond, "lt_1s"},
		{time.Second, "lt_" + bucketBoundLabel(slowRequestThreshold)},
		{slowRequestThreshold - time.Millisecond, "lt_" + bucketBoundLabel(slowRequestThreshold)},
		{slowRequestThreshold, "gte_" + bucketBoundLabel(slowRequestThreshold)},
		{slowRequestThreshold + time.Hour, "gte_" + bucketBoundLabel(slowRequestThreshold)},
		{-time.Second, "lt_100ms"},
	} {
		if got := durationBucket(tc.d); got != tc.want {
			t.Errorf("durationBucket(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

// TestMigrationDurationBucket pins the migration-duration histogram at each rung.
func TestMigrationDurationBucket(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "lt_30s"},
		{29*time.Second + 999*time.Millisecond, "lt_30s"},
		{30 * time.Second, "lt_2m"},
		{119 * time.Second, "lt_2m"},
		{2 * time.Minute, "lt_10m"},
		{9*time.Minute + 59*time.Second, "lt_10m"},
		{10 * time.Minute, "lt_30m"},
		{29*time.Minute + 59*time.Second, "lt_30m"},
		{30 * time.Minute, "gte_30m"},
		{-time.Minute, "lt_30s"},
	} {
		if got := migcontract.MigrationDurationBucket(tc.d); got != tc.want {
			t.Errorf("MigrationDurationBucket(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

// TestBucketBoundLabel pins the label fragment: whole seconds as "5s", else ms.
func TestBucketBoundLabel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "0s"},
		{5 * time.Second, "5s"},
		{1500 * time.Millisecond, "1500ms"},
		{250 * time.Millisecond, "250ms"},
		{2*time.Minute + 500*time.Millisecond, "120500ms"},
	} {
		if got := bucketBoundLabel(tc.d); got != tc.want {
			t.Errorf("bucketBoundLabel(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

// Concurrent publishExpvars must not panic on duplicate registration:
// the check-then-publish pair is serialised, and every caller still
// rebinds the gauges to its own App.
func TestPublishExpvarsConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				publishExpvars(&App{})
			}
		}()
	}
	wg.Wait()
}

// TestPublishExpvarsRebindsToLatestApp pins the rebinding contract that lets
// Run() be invoked more than once per process (tests do): a second
// publishExpvars with a fresh App must not panic on duplicate registration,
// and scrapes must report the new App's counters as valid JSON.
func TestPublishExpvarsRebindsToLatestApp(t *testing.T) {
	first := &App{migrationsStarted: 1, migrationsFailed: 2}
	publishExpvars(first)

	if got, want := expvar.Get("migrations_started").String(), "1"; got != want {
		t.Fatalf("migrations_started after first publish = %s, want %s", got, want)
	}

	second := &App{migrationsStarted: 7, migrationsSucceeded: 3, migrationsFailed: 5}
	publishExpvars(second)

	for _, c := range []struct{ name, want string }{
		{"migrations_started", "7"},
		{"migrations_succeeded", "3"},
		{"migrations_failed", "5"},
	} {
		got := expvar.Get(c.name).String()
		if got != c.want {
			t.Errorf("%s after rebind = %s, want %s", c.name, got, c.want)
		}
		var decoded any
		if err := json.Unmarshal([]byte(got), &decoded); err != nil {
			t.Errorf("%s is not valid JSON: %v", c.name, err)
		}
	}
}
