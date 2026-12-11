package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// The empty-queue Warn is the adoption-miss signal (kata-shim cold-creates
// silently otherwise), but with vm_cache_number=1 every sandbox calls
// GetBaseVM: a per-call Warn buries it. One Warn per offer-epoch, while
// fEmptyQueue still counts every call.
func TestGetBaseVM_EmptyQueueWarnsOncePerEpoch(t *testing.T) {
	// Not parallel: swaps slog.Default().
	orig := slog.Default()
	t.Cleanup(func() { slog.SetDefault(orig) })
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))

	srv := NewServer()
	countWarns := func() int {
		n := 0
		for _, line := range bytes.Split(buf.Bytes(), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var entry map[string]any
			if err := json.Unmarshal(line, &entry); err != nil {
				continue
			}
			if entry["msg"] == "Factory VM queue empty; shim will cold-create" {
				n++
			}
		}
		return n
	}
	before := fEmptyQueue.Value()
	for range 3 {
		if _, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{}); status.Code(err) != codes.Unavailable {
			t.Fatalf("GetBaseVM empty status = %v, want Unavailable", err)
		}
	}
	if got := countWarns(); got != 1 {
		t.Fatalf("empty-queue Warns in one epoch = %d, want 1; output:\n%s", got, buf.String())
	}
	if delta := fEmptyQueue.Value() - before; delta != 3 {
		t.Fatalf("fEmptyQueue delta = %d, want 3 (every call still counted)", delta)
	}
	// An offer resets the epoch: the next empty serve warns again.
	srv.OfferVMFrom(MigrationState{ID: "m1"}, "")
	if _, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{}); err != nil {
		t.Fatalf("GetBaseVM after offer: %v", err)
	}
	if _, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("GetBaseVM drained status = %v, want Unavailable", err)
	}
	if got := countWarns(); got != 2 {
		t.Fatalf("empty-queue Warns after re-offer+serve = %d, want 2; output:\n%s", got, buf.String())
	}
	if !strings.Contains(buf.String(), "queue_depth") {
		t.Fatalf("empty-queue line lacks queue_depth field:\n%s", buf.String())
	}
}
