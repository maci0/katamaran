//go:build linux

package main

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	taskAPI "github.com/containerd/containerd/api/runtime/task/v3"
	"google.golang.org/protobuf/proto"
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

// TestRunDeleteWithClock_UsesInjectedClock pins the delete-command
// seam: the DeleteResponse ExitedAt stamp comes from the injected
// clock, not time.Now, so a scripted delete-command replay emits
// the same bytes. runDeleteWithClock writes the marshaled response
// to stdout; capture it by swapping os.Stdout is racy in parallel
// tests, so this test is not parallel and restores the pipe.
func TestRunDeleteWithClock_UsesInjectedClock(t *testing.T) {
	// Not parallel: swaps os.Stdout.
	base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	run := func() time.Time {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("pipe: %v", err)
		}
		orig := os.Stdout
		os.Stdout = w
		err = runDeleteWithClock(func(string, ...any) {}, func() time.Time { return base })
		_ = w.Close()
		os.Stdout = orig
		if err != nil {
			t.Fatalf("runDeleteWithClock: %v", err)
		}
		data, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("read pipe: %v", err)
		}
		var resp taskAPI.DeleteResponse
		if err := proto.Unmarshal(data, &resp); err != nil {
			t.Fatalf("unmarshal DeleteResponse: %v", err)
		}
		return resp.ExitedAt.AsTime()
	}
	first, second := run(), run()
	if !first.Equal(base) || !second.Equal(base) {
		t.Fatalf("delete stamps = %v, %v; want %v", first, second, base)
	}
	// Nil clock falls back to wall time: stamp lands near real now.
	{
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("pipe: %v", err)
		}
		orig := os.Stdout
		os.Stdout = w
		before := time.Now()
		err = runDeleteWithClock(func(string, ...any) {}, nil)
		_ = w.Close()
		os.Stdout = orig
		if err != nil {
			t.Fatalf("nil-clock runDeleteWithClock: %v", err)
		}
		data, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("read pipe: %v", err)
		}
		var resp taskAPI.DeleteResponse
		if err := proto.Unmarshal(data, &resp); err != nil {
			t.Fatalf("unmarshal DeleteResponse: %v", err)
		}
		if got := resp.ExitedAt.AsTime(); got.Before(before) {
			t.Fatalf("nil-clock stamp = %v, want >= %v", got, before)
		}
	}
}
