package factory

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// TestTryLoadFromSandboxIncompletePersistKeepsPolling pins that a
// persist.json whose HypervisorConfig is missing does not install an
// unusable VMConfig: the loader reports not-loaded (so the startup poller
// keeps retrying) and Config stays Unavailable instead of serving a
// null-config blob forever.
func TestTryLoadFromSandboxIncompletePersistKeepsPolling(t *testing.T) {
	t.Parallel()

	sbsDir := t.TempDir()
	persist := []byte(`{
		"Config": {
			"HypervisorType": "qemu",
			"KataAgentConfig": {"debug": true}
		}
	}`)
	writePersistJSON(t, sbsDir, "sandbox-a", persist)

	srv := NewServer()
	if tryLoadFromSandbox(srv, sbsDir) {
		t.Fatal("tryLoadFromSandbox returned true for persist.json with no HypervisorConfig")
	}
	if _, err := srv.Config(context.Background(), &emptypb.Empty{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("Config status = %v, want %v; err=%v", status.Code(err), codes.Unavailable, err)
	}
}
