package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// TestExpiryCountsIntoAggregate pins the alert contract for TTL expiry:
// an expired offer must advance vm_expired and factory_errors_total, or
// KatamaranFactoryErrors cannot see offers expiring before adoption
// (the Warn line alone counted nothing). Also pins ttl_ms as the
// canonical millisecond field (logging.DurationMS invariant).
func TestExpiryCountsIntoAggregate(t *testing.T) {
	// Not parallel: swaps slog.Default() and asserts process-global deltas.
	orig := slog.Default()
	t.Cleanup(func() { slog.SetDefault(orig) })
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))

	expiredBefore := fExpired.Value()
	aggBefore := factoryErrorsTotal.Value()
	srv := NewServer()
	srv.OfferVM(MigrationState{ID: "stale", QEMUPid: 999})
	srv.mu.Lock()
	srv.queue[0].offered = time.Now().Add(-queuedVMTTL - time.Second)
	srv.mu.Unlock()
	if _, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("GetBaseVM on expired offer: err=%v, want Unavailable", err)
	}
	if got := fExpired.Value() - expiredBefore; got != 1 {
		t.Fatalf("vm_expired delta = %d, want 1", got)
	}
	if got := factoryErrorsTotal.Value() - aggBefore; got != 1 {
		t.Fatalf("factory_errors_total delta = %d, want 1 (expiry must mirror into the alerted aggregate)", got)
	}
	found := false
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		if entry["msg"] == "Factory VM queue entry expired before adoption" {
			found = true
			// 5m TTL = 300000ms. Absence of "ttl" is the invariant.
			if entry["ttl_ms"] != float64(300000) {
				t.Errorf("ttl_ms = %v, want 300000", entry["ttl_ms"])
			}
			if _, stale := entry["ttl"]; stale {
				t.Errorf("stale ttl field present; canonical key is ttl_ms: %v", entry)
			}
		}
	}
	if !found {
		t.Fatalf("expiry log line missing; logs:\n%s", buf.String())
	}
}
