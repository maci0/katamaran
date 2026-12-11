package factory

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// TestServerQuitHonorsCallerContext pins that Quit shares the sibling RPC
// contract (Config/GetBaseVM/Status in server_ctx_test.go): a caller whose
// context is already canceled/expired gets Canceled/DeadlineExceeded and
// the server is NOT quit — a gone caller's Quit must not shut the factory
// down as a side effect it will never learn about.
func TestServerQuitHonorsCallerContext(t *testing.T) {
	t.Parallel()
	srv := NewServer()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := srv.Quit(canceledCtx, &emptypb.Empty{}); status.Code(err) != codes.Canceled {
		t.Fatalf("Quit canceled context: err=%v, want Canceled", err)
	}
	select {
	case <-srv.QuitCh():
		t.Fatal("Quit with canceled context closed the quit channel")
	default:
	}

	expiredCtx, cancelNow := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancelNow()
	time.Sleep(2 * time.Millisecond)
	if _, err := srv.Quit(expiredCtx, &emptypb.Empty{}); status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("Quit expired context: err=%v, want DeadlineExceeded", err)
	}
	select {
	case <-srv.QuitCh():
		t.Fatal("Quit with expired context closed the quit channel")
	default:
	}

	if _, err := srv.Quit(context.Background(), &emptypb.Empty{}); err != nil {
		t.Fatalf("Quit live context: %v", err)
	}
	select {
	case <-srv.QuitCh():
	default:
		t.Fatal("Quit live context did not close the quit channel")
	}
}
