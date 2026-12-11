package factory

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// TestServerClock_ExpiryReplayIdentical is the factory determinism gate:
// with a scripted clock, the same offer/expire/serve script makes the
// same TTL decision on both runs. Without the seam, OfferVM/GetBaseVM/
// Status read time.Now() directly, so a replayed script could not
// reproduce its own expiry outcome without sleeping out the 5m TTL.
func TestServerClock_ExpiryReplayIdentical(t *testing.T) {
	t.Parallel()
	run := func() (served string, expired bool) {
		base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
		now := base
		srv := NewServer()
		srv.clock = func() time.Time { return now }
		srv.OfferVM(MigrationState{ID: "mig-1", QEMUPid: 101})
		// Advance scripted time past the TTL, then serve: must expire.
		now = base.Add(queuedVMTTL + time.Second)
		got, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{})
		if err != nil {
			if status.Code(err) == codes.Unavailable {
				return "", true
			}
			t.Fatalf("GetBaseVM: %v", err)
		}
		return got.Id, false
	}
	firstServed, firstExpired := run()
	secondServed, secondExpired := run()
	if firstServed != secondServed || firstExpired != secondExpired {
		t.Fatalf("scripted-clock replay diverged: first (%q,%v) second (%q,%v)",
			firstServed, firstExpired, secondServed, secondExpired)
	}
	if !firstExpired {
		t.Fatal("offer past queuedVMTTL was served, want expiry under scripted clock")
	}
}

// TestServerClock_FreshOfferServedUnderScript pins the other side of the
// expiry pair: on send (offer stamp) and on serve, a scripted clock that
// has not passed the TTL serves the VM. Pairing both directions keeps
// the seam from passing by always expiring.
func TestServerClock_FreshOfferServedUnderScript(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, time.September, 18, 1, 2, 3, 0, time.UTC)
	now := base
	srv := NewServer()
	srv.clock = func() time.Time { return now }
	srv.OfferVM(MigrationState{ID: "mig-fresh", QEMUPid: 102})
	now = base.Add(time.Minute) // well within queuedVMTTL
	got, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetBaseVM fresh offer: %v", err)
	}
	if got.Id != "mig-fresh" {
		t.Fatalf("GetBaseVM Id = %q, want mig-fresh", got.Id)
	}
}
