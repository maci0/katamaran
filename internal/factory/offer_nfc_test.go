package factory

import (
	"context"
	"testing"

	"google.golang.org/protobuf/types/known/emptypb"
)

// An NFD re-offer of a queued VM under the same ID must replace the
// queued entry in place, not queue a second copy of one migrated QEMU
// for two shims to adopt. Retraction by the NFC twin ID drops it too.
func TestOfferVM_NFDReofferReplaces(t *testing.T) {
	t.Parallel()
	srv := NewServer()
	srv.OfferVM(MigrationState{ID: "cafe\u0301-1", QEMUPid: 101, CPU: 2, Memory: 1024})
	srv.OfferVM(MigrationState{ID: "caf\u00e9-1", QEMUPid: 202, CPU: 2, Memory: 1024})
	st, err := srv.Status(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(st.Vmstatus) != 1 || st.Vmstatus[0].Pid != 202 {
		t.Fatalf("queue = %+v, want one entry with replacement pid 202", st.Vmstatus)
	}
	got, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetBaseVM: %v", err)
	}
	if got.Id != "caf\u00e9-1" {
		t.Fatalf("served id = %q, want NFC re-offer", got.Id)
	}
	if _, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{}); err == nil {
		t.Fatal("second GetBaseVM served the duplicate NFC/NFD offer")
	}
	// Retract by the other spelling too.
	srv.OfferVM(MigrationState{ID: "cafe\u0301-2", QEMUPid: 303, CPU: 2, Memory: 1024})
	dropped := srv.RetractVM("caf\u00e9-2", "")
	if len(dropped) != 1 {
		t.Fatalf("RetractVM(NFC twin) dropped %v, want the NFD entry", dropped)
	}
	if _, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{}); err == nil {
		t.Fatal("retracted NFD entry was still served")
	}
}
