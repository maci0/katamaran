//go:build linux

package main

import (
	"context"
	"testing"
	"time"

	taskAPI "github.com/containerd/containerd/api/runtime/task/v3"
)

// A second Delete before QEMU has exited must report the same exit
// stamp as the first: containerd may retry Delete, and two different
// ExitedAt values for one task make the recorded exit depend on how
// many times the RPC landed.
func TestDeleteTwiceBeforeExitReportsSameStamp(t *testing.T) {
	t.Parallel()
	svc := newAdoptedTaskService(func(string, ...any) {})
	svc.qemuPid = 0 // no cgroup cleanup attempted
	first, err := svc.Delete(context.Background(), &taskAPI.DeleteRequest{})
	if err != nil {
		t.Fatalf("first Delete: %v", err)
	}
	if first.ExitedAt == nil || first.ExitedAt.AsTime().IsZero() {
		t.Fatalf("first Delete ExitedAt = %v, want a stamped time", first.ExitedAt)
	}
	time.Sleep(2 * time.Millisecond)
	second, err := svc.Delete(context.Background(), &taskAPI.DeleteRequest{})
	if err != nil {
		t.Fatalf("second Delete: %v", err)
	}
	if !second.ExitedAt.AsTime().Equal(first.ExitedAt.AsTime()) {
		t.Fatalf("duplicate Delete ExitedAt = %v, want first Delete stamp %v", second.ExitedAt.AsTime(), first.ExitedAt.AsTime())
	}
	// The recorded state must match the reported stamp, not stay zero
	// while the response fabricates one.
	st, err := svc.State(context.Background(), &taskAPI.StateRequest{})
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if st.ExitedAt == nil || !st.ExitedAt.AsTime().Equal(first.ExitedAt.AsTime()) {
		t.Fatalf("State ExitedAt = %v after Delete, want Delete stamp %v", st.ExitedAt, first.ExitedAt.AsTime())
	}
}

// Once Delete records the terminal state, watchExit observing the
// process gone must not overwrite it: the first terminal record wins,
// so a retried/redelivered exit observation cannot rewrite a task's
// exit time after containerd already consumed it.
func TestWatchExitDoesNotOverwriteDeleteRecord(t *testing.T) {
	t.Parallel()
	svc := newAdoptedTaskService(func(string, ...any) {})
	svc.qemuPid = 0 // pidAlive(0) is false: watchExit sees "gone" at once
	first, err := svc.Delete(context.Background(), &taskAPI.DeleteRequest{})
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	svc.watchExit()
	wait, err := svc.Wait(context.Background(), &taskAPI.WaitRequest{})
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if !wait.ExitedAt.AsTime().Equal(first.ExitedAt.AsTime()) {
		t.Fatalf("Wait ExitedAt = %v, want Delete stamp %v (watchExit overwrote it)", wait.ExitedAt.AsTime(), first.ExitedAt.AsTime())
	}
}

// A retried Create for the adopted task answers from recorded state
// without touching the cgroup tree; a Create for a different task on a
// shim already holding one is refused instead of rebinding the shim to
// another sandbox's QEMU.
func TestDuplicateCreateReturnsRecordedPid(t *testing.T) {
	t.Parallel()
	svc := newAdoptedTaskService(func(string, ...any) {})
	svc.id = "task-1"
	svc.qemuPid = 4242
	svc.startedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	resp, err := svc.Create(context.Background(), &taskAPI.CreateTaskRequest{ID: "task-1"})
	if err != nil {
		t.Fatalf("duplicate Create: %v", err)
	}
	if resp.Pid != 4242 {
		t.Fatalf("duplicate Create pid = %d, want recorded 4242", resp.Pid)
	}
	if !svc.startedAt.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("duplicate Create reset startedAt to %v", svc.startedAt)
	}
	if _, err := svc.Create(context.Background(), &taskAPI.CreateTaskRequest{ID: "task-2"}); err == nil {
		t.Fatal("Create for a different task on a shim holding task-1 succeeded, want refusal")
	}
}

// State on a still-running task must not report an exit instant:
// timestamppb.New(zero) is year 1, which consumers read as a real
// exit time. While running, ExitedAt is nil; after Delete stamps it,
// State reports that stamp (covered above).
func TestStateWhileRunningHasNoExitedAt(t *testing.T) {
	t.Parallel()
	svc := newAdoptedTaskService(func(string, ...any) {})
	svc.qemuPid = 4242
	st, err := svc.State(context.Background(), &taskAPI.StateRequest{})
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if st.Status != 2 { // taskTypes.Status_RUNNING
		t.Fatalf("State status = %v, want RUNNING", st.Status)
	}
	if st.ExitedAt != nil {
		t.Fatalf("running State ExitedAt = %v, want nil (no exit instant yet, not year 1)", st.ExitedAt)
	}
}
