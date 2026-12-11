package factory

import (
	"context"
	"testing"

	"google.golang.org/protobuf/types/known/emptypb"
)

// A duplicate offer of an already-queued VM (watcher rescan, rewritten
// meta with identical content) must not queue a second copy: one QEMU
// can be adopted once, and two queue entries would hand its pid to two
// shims.
func TestServerOfferVMDuplicateIgnored(t *testing.T) {
	t.Parallel()
	srv := NewServer()
	st := MigrationState{ID: "mig-1", QEMUPid: 101, CPU: 2, Memory: 1024}
	srv.OfferVM(st)
	srv.OfferVM(st)
	assertStatus(t, srv, []wantVMStatus{{pid: 101, cpu: 2, memory: 1024}})
	if _, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{}); err != nil {
		t.Fatalf("GetBaseVM: %v", err)
	}
	if _, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{}); err == nil {
		t.Fatal("second GetBaseVM served the duplicate offer")
	}
	srv.OfferVM(st)
	assertStatus(t, srv, []wantVMStatus{{pid: 101, cpu: 2, memory: 1024}})
}
