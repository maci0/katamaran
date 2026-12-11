package qmp

import (
	"encoding/json"
	"testing"
)

// TestBlockJobStatusTerminal pins the QMP JobStatus classification against
// the upstream enum: pending/aborting/undefined can never become ready, so
// they are terminal; concluded/null are terminal; the rest are not.
func TestBlockJobStatusTerminal(t *testing.T) {
	t.Parallel()
	terminal := []BlockJobStatus{
		BlockJobStatusConcluded, BlockJobStatusNull,
		BlockJobStatusPending, BlockJobStatusAborting, BlockJobStatusUndefined,
	}
	for _, s := range terminal {
		if !s.IsTerminal() {
			t.Errorf("status %q: IsTerminal = false, want true", s)
		}
	}
	for _, s := range []BlockJobStatus{BlockJobStatusCreated, BlockJobStatusRunning,
		BlockJobStatusPaused, BlockJobStatusReady, BlockJobStatusStandby, BlockJobStatusWaiting} {
		if s.IsTerminal() {
			t.Errorf("status %q: IsTerminal = true, want false", s)
		}
	}
}

func TestMigrateStatusNoneUnmarshal(t *testing.T) {
	t.Parallel()
	var info MigrateInfo
	if err := json.Unmarshal([]byte(`{"status":"none"}`), &info); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if info.Status != MigrateStatusNone {
		t.Fatalf("Status = %q, want %q", info.Status, MigrateStatusNone)
	}
}
