package logging

import (
	"testing"
	"time"
)

// DurationMS is the one canonical duration unit for log fields: the
// same span spelled "elapsed" arrived as ms, whole seconds, and
// microseconds at different sites, so no query could compare two
// binaries' numbers. Negative spans (clock step) clamp to 0.
func TestDurationMS(t *testing.T) {
	t.Parallel()
	tests := []struct {
		d    time.Duration
		want int64
	}{
		{0, 0},
		{999 * time.Microsecond, 0},
		{1500 * time.Microsecond, 1},
		{2500 * time.Millisecond, 2500},
		{-5 * time.Second, 0},
	}
	for _, tt := range tests {
		if got := DurationMS(tt.d); got != tt.want {
			t.Errorf("DurationMS(%v) = %d, want %d", tt.d, got, tt.want)
		}
	}
}

// DurationMSCeil pins the round-up variant: a sub-millisecond RTT must
// not stamp rtt_ms=0 on the downtime-limit marker while its budget
// (2x RTT, rounded up) contributes 1ms to applied_ms.
func TestDurationMSCeil(t *testing.T) {
	t.Parallel()
	tests := []struct {
		d    time.Duration
		want int64
	}{
		{-5 * time.Second, 0},
		{0, 0},
		{time.Nanosecond, 1},
		{500 * time.Microsecond, 1},
		{999 * time.Microsecond, 1},
		{time.Millisecond, 1},
		{1500 * time.Microsecond, 2},
		{2500 * time.Millisecond, 2500},
	}
	for _, tt := range tests {
		if got := DurationMSCeil(tt.d); got != tt.want {
			t.Errorf("DurationMSCeil(%v) = %d, want %d", tt.d, got, tt.want)
		}
	}
}
