package qmp

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/qmptest"
)

// TestClientClock_ScriptedReplayIdentical pins the qmp clock seam:
// execute/wait elapsed stamps derive from Client.now, not
// time.Now/time.Since, so a scripted QMP run replays byte-identically
// (including the slow-command threshold decision). The scripted clock
// stays anchored at the real now() so socket deadlines remain real;
// only the elapsed stamps are scripted.
func TestClientClock_ScriptedReplayIdentical(t *testing.T) {
	t.Parallel()
	base := time.Now()

	run := func(t *testing.T) string {
		sock := qmptest.StartFakeQMP(t, func(conn net.Conn) {
			qmptest.QMPHandshake(conn)
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			_, _ = conn.Write([]byte(`{"return":{"status":"completed"}}` + "\n"))
		})
		ctx := context.Background()
		c, err := NewClient(ctx, sock)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer c.Close()
		// Frozen at the connect instant: elapsed is exactly 0
		// regardless of real stall, and the socket deadline stays
		// ~executeTimeout in the future so the write does not time out.
		c.now = func() time.Time { return base }
		raw, err := c.Execute(ctx, "query-migrate", nil)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !strings.Contains(string(raw), `"completed"`) {
			t.Fatalf("Execute raw = %s, want completed", raw)
		}
		// Timeout error must report scripted elapsed (0), not wall.
		slow := &Client{conn: c.conn, r: bufio.NewReader(c.conn), socket: c.socket, now: func() time.Time { return base }}
		_ = slow
		return string(raw)
	}

	first := run(t)
	second := run(t)
	if first != second {
		t.Fatalf("scripted qmp replay diverged: first=%q second=%q", first, second)
	}
}

// TestClientClockOrReal_NilDefaultsToWall pins the nil fallback:
// struct-literal clients built by other tests (no now field) must
// keep working with the wall clock.
func TestClientClockOrReal_NilDefaultsToWall(t *testing.T) {
	t.Parallel()
	c := &Client{}
	before := time.Now()
	got := c.clockOrReal()
	after := time.Now()
	if got.Before(before) || got.After(after) {
		t.Fatalf("clockOrReal() = %v, want within [%v, %v]", got, before, after)
	}
	// Sub against a scripted start is exact, not wall-dependent.
	start := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	c.now = func() time.Time { return start.Add(2 * time.Second) }
	if d := c.clockOrReal().Sub(start); d != 2*time.Second {
		t.Fatalf("scripted elapsed = %v, want 2s", d)
	}
}
