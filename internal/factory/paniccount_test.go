package factory

import "testing"

// TestRecordPanicMirrorsIntoAggregate pins the alert contract of the
// factory's log-based series: a recovered handler/poller panic must
// advance factory_errors_total, or the KatamaranFactoryErrors rule in
// deploy/monitoring.yaml cannot see it. Counters are process-global, so
// this asserts on deltas.
func TestRecordPanicMirrorsIntoAggregate(t *testing.T) {
	panicsBefore := fPanics.Value()
	aggBefore := factoryErrorsTotal.Value()
	RecordPanic()
	if got := fPanics.Value() - panicsBefore; got != 1 {
		t.Fatalf("panics delta = %d, want 1", got)
	}
	if got := factoryErrorsTotal.Value() - aggBefore; got != 1 {
		t.Fatalf("factory_errors_total delta = %d, want 1 (panic must mirror into the alerted aggregate)", got)
	}
	// Snapshot order is load-bearing for cmd/katamaran-factory's log
	// fields: panics sits between scanPanics and the aggregate.
	_, _, _, _, _, _, _, _, panics, agg := CountersSnapshot()
	if panics != fPanics.Value() || agg != factoryErrorsTotal.Value() {
		t.Fatalf("snapshot panics=%d agg=%d, want %d/%d", panics, agg, fPanics.Value(), factoryErrorsTotal.Value())
	}
}
