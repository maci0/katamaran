package factory

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// TestServerConfigStatusHonorCallerContext pins that Config and Status map
// a dead caller context to Canceled / DeadlineExceeded, like GetBaseVM,
// instead of ignoring the context (or, when no config is set yet,
// reporting a fabricated Unavailable config miss to a caller that is
// already gone).
func TestServerConfigStatusHonorCallerContext(t *testing.T) {
	t.Parallel()
	srv := NewServer()
	srv.SetConfig([]byte(`{}`), []byte(`{}`))

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := srv.Config(canceledCtx, &emptypb.Empty{}); status.Code(err) != codes.Canceled {
		t.Fatalf("Config canceled context: err=%v, want Canceled", err)
	}
	if _, err := srv.Status(canceledCtx, &emptypb.Empty{}); status.Code(err) != codes.Canceled {
		t.Fatalf("Status canceled context: err=%v, want Canceled", err)
	}

	expiredCtx, cancelNow := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancelNow()
	time.Sleep(2 * time.Millisecond)
	if _, err := srv.Config(expiredCtx, &emptypb.Empty{}); status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("Config expired context: err=%v, want DeadlineExceeded", err)
	}
	if _, err := srv.Status(expiredCtx, &emptypb.Empty{}); status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("Status expired context: err=%v, want DeadlineExceeded", err)
	}
}
