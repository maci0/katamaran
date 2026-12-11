package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/clispec"
	"github.com/maci0/katamaran/internal/factory"
	"github.com/maci0/katamaran/internal/factory/cachepb"
)

// TestRecoverUnaryInterceptor_PanicBecomesInternal pins the panic
// containment of the factory's gRPC interceptor: the factory is a
// long-lived node daemon, so a panicking handler must surface as a clean
// codes.Internal to the peer instead of tearing down the process (which
// would also kill the watcher goroutine feeding it).
func TestSchema(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	_, _, code, handled := clispec.Gate([]string{"schema"}, &stdout, &stderr, "katamaran-factory", buildinfo.Version, specDoc())
	if !handled || code != 0 || !strings.Contains(stdout.String(), `"clispec":"0.3"`) || !strings.Contains(stdout.String(), `"name":"serve"`) {
		t.Fatalf("schema handled=%v code=%d stdout=%s stderr=%s", handled, code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	_, _, code, _ = clispec.Gate([]string{"-o", "json", "schema", "missing"}, &stdout, &stderr, "katamaran-factory", buildinfo.Version, specDoc())
	clispec.Finish(&stderr, "json", code)
	if code != 2 || !strings.Contains(stderr.String(), `"kind":"usage"`) {
		t.Fatalf("usage code %d stderr %s", code, stderr.String())
	}
}

func TestRecoverUnaryInterceptor_PanicBecomesInternal(t *testing.T) {
	t.Parallel()

	info := &grpc.UnaryServerInfo{FullMethod: "/cachepb.CacheService/GetBaseVM"}
	resp, err := recoverUnaryInterceptor(context.Background(), &emptypb.Empty{}, info,
		func(context.Context, any) (any, error) { panic("synthetic handler panic") })

	if resp != nil {
		t.Fatalf("resp = %v, want nil on panic", resp)
	}
	if status.Code(err) != codes.Internal {
		t.Fatalf("status = %v, want %v; err=%v", status.Code(err), codes.Internal, err)
	}
	if errText := status.Convert(err).Message(); errText != "internal server error" {
		t.Fatalf("message = %q, want sanitized generic message (panic detail must not leak)", errText)
	}
}

// The interceptor must be transparent for healthy handlers: response and
// error pass through unchanged.
// TestSBSiblingDir pins the watch-dir to sbs-dir derivation: Clean before
// Dir so a root or separator-terminated watch dir still yields an absolute
// sibling ("/sbs"), not a working-directory-relative "sbs" that resolves
// wherever the daemon happened to launch from.
func TestSBSiblingDir(t *testing.T) {
	t.Parallel()
	cases := []struct{ watch, want string }{
		{"/run/vc/vm/", "/run/vc/sbs"},
		{"/run/vc/vm", "/run/vc/sbs"},
		{"/", "/sbs"},
	}
	for _, tc := range cases {
		got := sbSiblingDir(tc.watch)
		if got != tc.want {
			t.Errorf("watch %q: sbs dir = %q, want %q", tc.watch, got, tc.want)
		}
	}
}

func TestRecoverUnaryInterceptor_PassesThrough(t *testing.T) {
	t.Parallel()

	wantResp := &emptypb.Empty{}
	wantErr := errors.New("handler error")
	gotResp, gotErr := recoverUnaryInterceptor(context.Background(), &emptypb.Empty{},
		&grpc.UnaryServerInfo{FullMethod: "/cachepb.CacheService/Status"},
		func(context.Context, any) (any, error) { return wantResp, wantErr })

	if gotResp != wantResp || !errors.Is(gotErr, wantErr) {
		t.Fatalf("pass-through broken: resp=%v err=%v, want unchanged handler results", gotResp, gotErr)
	}
}

// TestRunProbeCLIHealthyAndUnhealthy pins the HEALTHCHECK contract: exit 0
// only when a live factory answers Status; 1 when the socket is missing;
// 2 on usage errors (unknown flag, positional arg, blank --listen). The
// probe hits the default socket path via the binary's own probe subcommand
// so the factory image needs no shell for its HEALTHCHECK.
func TestRunProbeCLIHealthyAndUnhealthy(t *testing.T) {
	t.Parallel()

	// Missing socket: unhealthy (1), never a false pass on a stale path.
	missing := filepath.Join(t.TempDir(), "nope.sock")
	if code := runProbeCLI([]string{"--listen", missing}); code != 1 {
		t.Fatalf("missing socket: code=%d, want 1", code)
	}
	// Usage errors are 2, distinct from unhealthy so a misconfigured
	// HEALTHCHECK is visible in `docker inspect` exit codes.
	if code := runProbeCLI([]string{"--bogus"}); code != 2 {
		t.Fatalf("unknown flag: code=%d, want 2", code)
	}
	if code := runProbeCLI([]string{"positional"}); code != 2 {
		t.Fatalf("positional arg: code=%d, want 2", code)
	}
	if code := runProbeCLI([]string{"--listen", "  "}); code != 2 {
		t.Fatalf("blank listen: code=%d, want 2", code)
	}

	// Live factory on a temp Unix socket: probe must pass.
	// Short MkdirTemp root, not t.TempDir(): Darwin's 104-byte sun_path
	// cap rejects /var/folders/... paths (see qmptest.TempDir).
	socketDir, err := os.MkdirTemp("", "kf")
	if err != nil {
		t.Fatalf("mkdir socket dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(socketDir) })
	socket := filepath.Join(socketDir, "factory.sock")
	lis, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	grpcServer := grpc.NewServer(grpc.UnaryInterceptor(recoverUnaryInterceptor))
	cachepb.RegisterCacheServiceServer(grpcServer, factory.NewServer())
	go func() { _ = grpcServer.Serve(lis) }()
	defer grpcServer.Stop()

	if code := runProbeCLI([]string{"--listen", socket}); code != 0 {
		t.Fatalf("live factory: code=%d, want 0", code)
	}
}
