package qmp

import (
	"context"
	"testing"
	"time"
)

// TestIODeadlineAt_ScriptedClockDecidesAlone pins the replay half of the
// pair: with a fixed scripted anchor, the same context deadline and
// budget yield the same socket deadline on both runs. Pairing anchor
// and remainder on one clock keeps a scripted replay byte-identical;
// measuring the remainder from the real clock while anchoring at the
// scripted reading leaked real elapsed time into the deadline.
func TestIODeadlineAt_ScriptedClockDecidesAlone(t *testing.T) {
	t.Parallel()
	anchor := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	ctx, cancel := context.WithDeadline(context.Background(), anchor.Add(5*time.Second))
	defer cancel()
	first := ioDeadlineAt(anchor, ctx, time.Minute)
	second := ioDeadlineAt(anchor, ctx, time.Minute)
	if !first.Equal(second) {
		t.Fatalf("scripted ioDeadlineAt diverged: first %v second %v", first, second)
	}
	if want := anchor.Add(5 * time.Second); !first.Equal(want) {
		t.Fatalf("scripted ioDeadlineAt = %v, want anchor+5s %v", first, want)
	}
	if got := ioDeadlineAt(anchor, ctx, 2*time.Second); !got.Equal(anchor.Add(2 * time.Second)) {
		t.Fatalf("scripted ioDeadlineAt budget = %v, want anchor+2s", got)
	}
}
