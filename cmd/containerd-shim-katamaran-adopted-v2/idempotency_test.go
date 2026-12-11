//go:build linux

package main

import (
	"context"
	"testing"
	"time"

	taskAPI "github.com/containerd/containerd/api/runtime/task/v3"
)

// TestCreate_RerunConverges pins run-twice safety: a retried Create for
// the same task id returns the recorded pid without re-resolving, so a
// second execution after a lost response leaves the same state as one.
func TestCreate_RerunConverges(t *testing.T) {
	s := newAdoptedTaskService(func(string, ...any) {})
	s.mu.Lock()
	s.id = "task-1"
	s.qemuPid = 4242
	s.startedAt = time.Unix(1_700_000_000, 0)
	s.mu.Unlock()

	resp, err := s.Create(context.Background(), &taskAPI.CreateTaskRequest{ID: "task-1"})
	if err != nil {
		t.Fatalf("rerun Create: %v", err)
	}
	if resp.Pid != 4242 {
		t.Fatalf("rerun Create pid = %d, want recorded 4242", resp.Pid)
	}
	s.mu.Lock()
	startedAt := s.startedAt
	s.mu.Unlock()
	if !startedAt.Equal(time.Unix(1_700_000_000, 0)) {
		t.Fatalf("rerun Create restamped startedAt to %v, want unchanged", startedAt)
	}
}

// TestDelete_RerunConverges pins that a second Delete (containerd retry
// after a lost response) returns the same recorded exit state instead of
// stamping a fresh ExitedAt each time.
func TestDelete_RerunConverges(t *testing.T) {
	s := newAdoptedTaskService(func(string, ...any) {})
	s.mu.Lock()
	s.id = "task-1"
	s.qemuPid = 4242
	s.exited = true
	s.exitCode = 3
	s.exitedAt = time.Unix(1_700_000_000, 0)
	s.mu.Unlock()

	first, err := s.Delete(context.Background(), &taskAPI.DeleteRequest{})
	if err != nil {
		t.Fatalf("first Delete: %v", err)
	}
	second, err := s.Delete(context.Background(), &taskAPI.DeleteRequest{})
	if err != nil {
		t.Fatalf("rerun Delete: %v", err)
	}
	if second.Pid != first.Pid || second.ExitStatus != first.ExitStatus {
		t.Fatalf("rerun Delete = %+v, want same as first %+v", second, first)
	}
	if got := second.ExitedAt.AsTime(); !got.Equal(first.ExitedAt.AsTime()) {
		t.Fatalf("rerun Delete ExitedAt = %v, want %v", got, first.ExitedAt.AsTime())
	}
}

// TestKill_AlreadyGoneConvergesKeepsAliveCheck documents the ESRCH path:
// with no recorded pid Kill is a no-op success, so repeated kills before
// Create converge. (The live-pid signal path needs a real QEMU pid and
// stays covered by the ESRCH branch in Kill itself.)
func TestKill_AlreadyGoneConverges(t *testing.T) {
	s := newAdoptedTaskService(func(string, ...any) {})
	for i := 0; i < 2; i++ {
		if _, err := s.Kill(context.Background(), &taskAPI.KillRequest{Signal: 9}); err != nil {
			t.Fatalf("Kill rerun %d: %v", i, err)
		}
	}
	// The no-pid path must stay a pure no-op: Kill recording an exit
	// state here would make a later Create/Delete for a task that
	// never started report a phantom exit.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.qemuPid != 0 || s.exited {
		t.Fatalf("Kill with no pid mutated state: qemuPid=%d exited=%v, want unset", s.qemuPid, s.exited)
	}
}
