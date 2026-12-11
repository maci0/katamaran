package factory

import (
	"context"
	"testing"

	"google.golang.org/protobuf/types/known/emptypb"
)

// TestServerOfferVMReplacesSameID locks the dedup contract: a migration
// re-offered under the same ID (the watcher re-offers when a reused
// sandbox path is republished with new content) must replace its queued
// entry, not queue a second copy a later GetBaseVM could hand out.
func TestServerOfferVMReplacesSameID(t *testing.T) {
	t.Parallel()

	srv := NewServer()
	srv.OfferVM(MigrationState{ID: "mig-dup", QEMUPid: 101})
	srv.OfferVM(MigrationState{ID: "mig-other", QEMUPid: 102})
	srv.OfferVM(MigrationState{ID: "mig-dup", QEMUPid: 201})

	st, err := srv.Status(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(st.Vmstatus) != 2 {
		t.Fatalf("queue depth = %d, want 2 (duplicate offer must not queue a second copy)", len(st.Vmstatus))
	}
	got, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetBaseVM: %v", err)
	}
	if got.Id != "mig-dup" {
		t.Fatalf("GetBaseVM Id = %q, want the replacement mig-dup", got.Id)
	}
	if st.Vmstatus[0].Pid != 201 {
		t.Fatalf("Status shows pid %d for the replaced entry, want 201", st.Vmstatus[0].Pid)
	}
}
