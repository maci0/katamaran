package factory

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/emptypb"
)

// TestServerPID_ScriptedReplayIdentical pins the PID seam paired with
// the clock seam: Status reports the injected pidSource, so the same
// scripted Status reply replays byte-identically instead of leaking
// the host process identity. The nil fallback stays os.Getpid.
func TestServerPID_ScriptedReplayIdentical(t *testing.T) {
	t.Parallel()
	run := func() int64 {
		base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
		srv := NewServer()
		srv.clock = func() time.Time { return base }
		srv.pidSource = func() int64 { return 4242 }
		srv.OfferVM(MigrationState{ID: "mig-1", QEMUPid: 101})
		st, err := srv.Status(context.Background(), &emptypb.Empty{})
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		return st.Pid
	}
	if first, second := run(), run(); first != 4242 || second != 4242 {
		t.Fatalf("scripted Status Pid diverged: first %d second %d, want 4242", first, second)
	}
	plain := NewServer()
	if got := plain.pidOrReal(); got <= 0 {
		t.Fatalf("nil pidSource pid = %d, want os.Getpid fallback", got)
	}
}
