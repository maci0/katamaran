package main

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	"github.com/maci0/katamaran/internal/testutil"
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

// TestRecoverUnaryInterceptor_PanicCounted pins the alert contract: a
// recovered handler panic advances panics_total and the alerted
// factory_errors_total aggregate, or it pages nobody. Not Parallel:
// the counters are process-global (see internal/factory's
// TestRecordPanicMirrorsIntoAggregate), so a parallel sibling panic
// would inflate the delta this test asserts on.
func TestRecoverUnaryInterceptor_PanicCounted(t *testing.T) {
	// Not parallel: asserts on process-global panic counter deltas, and
	// TestRecoverUnaryInterceptor_PanicBecomesInternal (parallel) also
	// records a panic — running concurrently would double the delta.
	_, _, _, _, _, _, _, _, panicsBefore, aggBefore := factory.CountersSnapshot()
	info := &grpc.UnaryServerInfo{FullMethod: "/cachepb.CacheService/GetBaseVM"}
	_, _ = recoverUnaryInterceptor(context.Background(), &emptypb.Empty{}, info,
		func(context.Context, any) (any, error) { panic("synthetic handler panic") })
	_, _, _, _, _, _, _, _, panics, agg := factory.CountersSnapshot()
	if panics-panicsBefore != 1 || agg-aggBefore != 1 {
		t.Fatalf("panics delta %d agg delta %d, want 1/1", panics-panicsBefore, agg-aggBefore)
	}
}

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
	if code := runProbeCLI([]string{"--listen", missing}, io.Discard, io.Discard, false); code != 1 {
		t.Fatalf("missing socket: code=%d, want 1", code)
	}
	// Usage errors are 2, distinct from unhealthy so a misconfigured
	// HEALTHCHECK is visible in `docker inspect` exit codes.
	if code := runProbeCLI([]string{"--bogus"}, io.Discard, io.Discard, false); code != 2 {
		t.Fatalf("unknown flag: code=%d, want 2", code)
	}
	if code := runProbeCLI([]string{"positional"}, io.Discard, io.Discard, false); code != 2 {
		t.Fatalf("positional arg: code=%d, want 2", code)
	}
	if code := runProbeCLI([]string{"--listen", "  "}, io.Discard, io.Discard, false); code != 2 {
		t.Fatalf("blank listen: code=%d, want 2", code)
	}

	// Live factory on a temp Unix socket: probe must pass.
	socketDir := testutil.ShortTempDir(t)
	socket := filepath.Join(socketDir, "factory.sock")
	lis, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	grpcServer := grpc.NewServer(grpc.UnaryInterceptor(recoverUnaryInterceptor))
	cachepb.RegisterCacheServiceServer(grpcServer, factory.NewServer())
	go func() { _ = grpcServer.Serve(lis) }()
	defer grpcServer.Stop()

	if code := runProbeCLI([]string{"--listen", socket}, io.Discard, io.Discard, false); code != 0 {
		t.Fatalf("live factory: code=%d, want 0", code)
	}
}

// TestRunProbeCLIHelpAndUsageOutput pins probe's streams: help goes to
// stdout with exit 0, usage errors go to stderr with exit 2. The probe
// previously discarded flag output, so `probe --help` and every usage
// error exited 2 silently.
func TestRunProbeCLIHelpAndUsageOutput(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--help"}, {"-h"}} {
		var stdout, stderr bytes.Buffer
		if code := runProbeCLI(args, &stdout, &stderr, false); code != 0 || !strings.Contains(stdout.String(), "usage: katamaran-factory probe") || stderr.Len() != 0 {
			t.Fatalf("probe %v: code=%d stdout=%q stderr=%q, want help on stdout exit 0", args, code, stdout.String(), stderr.String())
		}
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--bogus"}, "flag provided but not defined"},
		{[]string{"positional"}, "unexpected arguments: positional"},
		{[]string{"--listen", "  "}, "--listen must not be empty"},
		{[]string{"--listen", "relative.sock"}, "--listen must be an absolute path"},
		{[]string{"--help", "extra"}, "unexpected arguments: extra"},
	} {
		var stdout, stderr bytes.Buffer
		if code := runProbeCLI(tc.args, &stdout, &stderr, false); code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.want) || !strings.Contains(stderr.String(), "usage: katamaran-factory probe") {
			t.Fatalf("probe %v: code=%d stdout=%q stderr=%q, want usage error on stderr exit 2", tc.args, code, stdout.String(), stderr.String())
		}
	}
	// Health flows stay silent on both streams: the HEALTHCHECK relies
	// on the exit code alone.
	missing := filepath.Join(t.TempDir(), "nope.sock")
	var stdout, stderr bytes.Buffer
	if code := runProbeCLI([]string{"--listen", missing}, &stdout, &stderr, false); code != 1 || stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("probe missing: code=%d stdout=%q stderr=%q, want silent exit 1", code, stdout.String(), stderr.String())
	}
}

// TestFactoryGateLeavesProbeForDispatch pins Gate's contract for the
// factory: `-o FMT probe` must leave `probe` in the returned args for
// main to dispatch, never strip it and start the server.
func TestFactoryGateLeavesProbeForDispatch(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	_, rest, code, handled := clispec.Gate([]string{"-o", "json", "probe", "--listen", "/tmp/x.sock"}, &stdout, &stderr, "katamaran-factory", buildinfo.Version, gateDoc(), printUsage)
	if handled || code != 0 || len(rest) != 3 || rest[0] != "probe" {
		t.Fatalf("handled=%v code=%d rest=%v stdout=%q stderr=%q", handled, code, rest, stdout.String(), stderr.String())
	}
	// The bare serve word still strips.
	stdout.Reset()
	stderr.Reset()
	_, rest, _, handled = clispec.Gate([]string{"serve", "--help"}, &stdout, &stderr, "katamaran-factory", buildinfo.Version, gateDoc(), printUsage)
	if !handled || strings.Contains(stderr.String(), "unexpected") {
		t.Fatalf("serve --help: handled=%v rest=%v stdout=%q stderr=%q", handled, rest, stdout.String(), stderr.String())
	}
}

// TestRemoveStaleSocket pins the startup symlink guard: a planted
// symlink (or regular file) at the listen path must fail closed and
// survive untouched, while a genuine stale socket is removed.
func TestRemoveStaleSocket(t *testing.T) {
	t.Parallel()
	dir := testutil.ShortTempDir(t)

	// Missing path: no-op.
	if err := removeStaleSocket(filepath.Join(dir, "missing.sock")); err != nil {
		t.Fatalf("missing: %v", err)
	}

	// Regular file: refused, left intact.
	reg := filepath.Join(dir, "reg.sock")
	if err := os.WriteFile(reg, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeStaleSocket(reg); err == nil {
		t.Fatal("regular file: want error, got nil")
	}
	if _, err := os.Lstat(reg); err != nil {
		t.Fatalf("regular file must survive: %v", err)
	}

	// Symlink to a regular file: refused, link and target both intact.
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.sock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := removeStaleSocket(link); err == nil {
		t.Fatal("symlink: want error, got nil")
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "y" {
		t.Fatalf("symlink target must survive: got=%q err=%v", got, err)
	}

	// Genuine stale socket: removed.
	sock := filepath.Join(dir, "stale.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	_ = lis.Close()
	if err := removeStaleSocket(sock); err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatalf("stale socket must be gone, lstat err=%v", err)
	}
}
