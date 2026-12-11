//go:build linux

package main

import (
	"testing"
	"time"
)

// TestShimLogTime_ScriptedClockReplay pins the shim log-prefix seam:
// the logFn in main stamped time.Now directly, escaping the scripted
// service clock, so a replayed RPC sequence could never log
// byte-identically. Nil falls back to wall time.
func TestShimLogTime_ScriptedClockReplay(t *testing.T) {
	// Not parallel: swaps package-level shimLogClock.
	base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	prev := shimLogClock
	shimLogClock = func() time.Time { return base }
	defer func() { shimLogClock = prev }()
	if got := shimLogTime(); !got.Equal(base) {
		t.Fatalf("shimLogTime() = %v, want scripted %v", got, base)
	}
	shimLogClock = nil
	before := time.Now()
	got := shimLogTime()
	if got.Before(before) {
		t.Fatalf("nil-clock shimLogTime() = %v, want >= %v", got, before)
	}
}
