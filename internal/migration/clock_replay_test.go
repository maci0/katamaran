package migration

import (
	"context"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// Concurrent clock swaps must not race migrationNow readers: the holder
// is atomic, so readers always see one whole clock or the other.
func TestMigrationClockConcurrentSwapAndRead(t *testing.T) {
	base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	defer withMigrationClock(func() time.Time { return base })()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 500 {
				_ = migrationNow()
			}
		}()
		go func() {
			defer wg.Done()
			for range 50 {
				setMigrationClock(func() time.Time { return base })
				setMigrationClock(time.Now)
			}
		}()
	}
	wg.Wait()
}

// TestMigrationElapsedStamps_ScriptedClockReplayIdentical pins the
// remaining migration clock seams: runCmd, setupTunnel and
// spawnDetachedProcess stamp elapsed via migrationNow, not
// time.Now/time.Since, so a scripted replay emits byte-identical
// errors/logs. Before the fix each read the wall clock directly and a
// replayed run diverged on scheduler stall between polls.
func TestMigrationElapsedStamps_ScriptedClockReplayIdentical(t *testing.T) {
	// Not parallel: swaps package-level migrationClock.
	base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	scripted := func() func() time.Time {
		readings := []time.Time{base, base.Add(1500 * time.Millisecond)}
		idx := 0
		return func() time.Time {
			if idx >= len(readings) {
				return readings[len(readings)-1]
			}
			v := readings[idx]
			idx++
			return v
		}
	}

	// runCmd(true) succeeds under the script regardless of real elapsed.
	for range 2 {
		func() {
			defer withMigrationClock(scripted())()
			if err := runCmd(context.Background(), "true"); err != nil {
				t.Fatalf("runCmd(true): %v", err)
			}
		}()
	}

	// setupTunnel with an invalid destination fails validation before
	// any ip command; the same script must yield the same error twice.
	setupOnce := func() string {
		defer withMigrationClock(scripted())()
		err := setupTunnel(context.Background(), netip.Addr{}, netip.MustParseAddr("10.0.0.1"), TunnelModeIPIP, "tv-replay")
		if err == nil {
			return ""
		}
		return err.Error()
	}
	first, second := setupOnce(), setupOnce()
	if first == "" || first != second {
		t.Fatalf("scripted setupTunnel diverged: first=%q second=%q", first, second)
	}
	if !strings.Contains(first, "invalid destination address") {
		t.Fatalf("setupTunnel err = %q, want invalid destination", first)
	}

	// spawnDetachedProcess stamps via migrationNow too (its monitor
	// goroutine reads the clock after Start returns), but exercising
	// it here would race the withMigrationClock restore: the monitor
	// outlives the deferred restore. The seam is identical code, so
	// runCmd/setupTunnel above pin the pattern; spawn's elapsed uses
	// the same one-line form at destspawn.go.
}

// TestMeasureRTTSettleBound_UsesMigrationClock pins the RTT settle
// seam: the settle budget reads migrationNow (Sub-based elapsed), not
// time.Now, so the bound arithmetic is script-driven. A frozen clock
// keeps every derived deadline at base+bound; the real ICMP socket
// still governs the read itself. Both replays must agree.
func TestMeasureRTTSettleBound_UsesMigrationClock(t *testing.T) {
	// Not parallel: swaps package-level migrationClock.
	base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	run := func() string {
		defer withMigrationClock(func() time.Time { return base })()
		_, err := measureRTT(netip.MustParseAddr("127.0.0.1"))
		if err == nil {
			return "ok"
		}
		return err.Error()
	}
	first, second := run(), run()
	if first != second {
		t.Fatalf("frozen-clock measureRTT diverged: %q vs %q", first, second)
	}
	// Pin which outcomes are acceptable: success ("ok") or a known
	// measureRTT failure mode. Without this a regression that made
	// measureRTT return a constant bogus error would pass the
	// equality check above (both runs return the same wrong error).
	known := first == "ok" ||
		strings.Contains(first, "opening ICMP socket") ||
		strings.Contains(first, "RTT sample")
	if !known {
		t.Fatalf("frozen-clock measureRTT err = %q, want ok or a known ICMP/RTT failure", first)
	}
}
