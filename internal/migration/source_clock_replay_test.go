package migration

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/icmp"

	"github.com/maci0/katamaran/internal/qmp"
	"github.com/maci0/katamaran/internal/qmptest"
)

// TestWaitForStorageSync_ScriptedClockAppearTimeoutReplay pins the
// migration clock seam: a job that never appears fails with
// "did not appear" iff scripted readings pass jobAppearTimeout after
// appearStart, regardless of real elapsed time. With time.Now hardwired
// here, the same empty script flips to context-canceled (or hangs)
// depending on scheduler stall between polls, so a replayed QMP script
// cannot reproduce its own failure mode.
func TestWaitForStorageSync_ScriptedClockAppearTimeoutReplay(t *testing.T) {
	// Not parallel: swaps package-level migrationClock.
	base := time.Date(2026, time.September, 18, 1, 0, 0, 0, time.UTC)
	advance := jobAppearTimeout + time.Second
	// Readings: appearStart, syncStart, then the not-appeared check is
	// already past timeout -> immediate deterministic failure, no ticker.
	readings := []time.Time{base, base, base.Add(advance)}
	idx := 0
	clock := func() time.Time {
		if idx >= len(readings) {
			return readings[len(readings)-1]
		}
		v := readings[idx]
		idx++
		return v
	}
	defer withMigrationClock(clock)()

	run := func() string {
		idx = 0
		sock := qmptest.StartScriptedQMP(t, map[string][]string{
			`"query-block-jobs"`: {`{"return":[]}`},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		client, err := qmp.NewClient(ctx, sock)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer client.Close()
		err = waitForStorageSync(ctx, client, "mirror-drive0")
		if err == nil {
			return ""
		}
		return err.Error()
	}
	first, second := run(), run()
	if first == "" || first != second {
		t.Fatalf("scripted appear-timeout diverged: first=%q second=%q", first, second)
	}
	const want = `block mirror job "mirror-drive0" did not appear`
	if first != want {
		t.Fatalf("err = %q, want %q", first, want)
	}
}

var _ = json.Marshal
var _ net.Conn

// TestMeasureRTT_SettleBoundElapsed pins the settle budget on elapsed Sub readings.
func TestMeasureRTT_SettleBoundElapsed(t *testing.T) {
	if c, err := icmp.ListenPacket("ip4:icmp", "0.0.0.0"); err != nil {
		t.Skipf("ICMP socket not available: %v", err)
	} else {
		_ = c.Close()
	}
	base := time.Date(2026, time.March, 29, 2, 0, 0, 0, time.UTC)
	past := base.Add(time.Hour)
	readings := []time.Time{base, past, past, past, past, past}
	idx := 0
	clock := func() time.Time {
		if idx >= len(readings) {
			return readings[len(readings)-1]
		}
		v := readings[idx]
		idx++
		return v
	}
	defer withMigrationClock(clock)()
	_, err := measureRTT(netip.MustParseAddr("127.0.0.1"))
	if err == nil || !strings.Contains(err.Error(), "RTT measurement abandoned") {
		t.Fatalf("err = %v, want settle-bound abandonment", err)
	}
}
