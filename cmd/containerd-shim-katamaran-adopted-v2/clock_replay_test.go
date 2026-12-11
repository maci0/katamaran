//go:build linux

package main

import (
	"context"
	"testing"
	"time"

	taskAPI "github.com/containerd/containerd/api/runtime/task/v3"
)

// TestAdoptedTaskService_ScriptedClockReplayIdentical pins the shim
// clock seam: Delete/State/Wait ExitedAt stamps derive from the
// injected now, not time.Now, so the same RPC sequence replays
// byte-identically. Before the fix Delete and watchExit restamped
// from the wall clock, escaping the seam the idempotency tests set
// startedAt/exitedAt through manually.
func TestAdoptedTaskService_ScriptedClockReplayIdentical(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)

	run := func() (deleteAt, stateAt time.Time) {
		s := newAdoptedTaskService(func(string, ...any) {})
		s.now = func() time.Time { return base }
		s.qemuPid = 4242
		resp, err := s.Delete(context.Background(), &taskAPI.DeleteRequest{})
		if err != nil {
			t.Fatalf("Delete: %v", err)
		}
		st, err := s.State(context.Background(), &taskAPI.StateRequest{ID: "x"})
		if err != nil {
			t.Fatalf("State: %v", err)
		}
		return resp.ExitedAt.AsTime(), st.ExitedAt.AsTime()
	}

	d1, s1 := run()
	d2, s2 := run()
	if !d1.Equal(base) || !s1.Equal(base) {
		t.Fatalf("scripted stamps = delete %v state %v, want %v", d1, s1, base)
	}
	if !d1.Equal(d2) || !s1.Equal(s2) {
		t.Fatalf("scripted replay diverged: (%v,%v) vs (%v,%v)", d1, s1, d2, s2)
	}

	// Nil clock (zero-value service) falls back to wall time.
	s := &adoptedTaskService{logFn: func(string, ...any) {}}
	before := time.Now()
	got := s.clockOrReal()
	after := time.Now()
	if got.Before(before) || got.After(after) {
		t.Fatalf("clockOrReal() = %v, want within [%v, %v]", got, before, after)
	}
}
