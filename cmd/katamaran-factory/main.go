// katamaran-factory is a gRPC server that implements Kata Containers'
// VM cache protocol (CacheService). It watches for completed live
// migrations and serves the migrated QEMU state to Kata shims, letting
// them adopt already-running VMs instead of cold-booting new ones.
//
// The server listens on a Unix socket and polls a configurable
// directory for migration-meta.json files produced by the destination
// katamaran process after migration completes.
//
// Activation status (current): the factory binds the configured Unix
// socket but Kata's vm_cache_endpoint feature requires the
// `kata-runtime factory init` lifecycle to register the factory with
// the runtime. With vm_cache_number=0 (the daemonset default, see
// the "Point Kata's vm_cache_endpoint at the katamaran factory
// socket" block in deploy/daemonset.yaml for why), kata-shim never
// dials this socket on the normal pod-creation path. Setting
// vm_cache_number=1 with our socket confused kata-shim into the
// cache-handshake codepath and timed out every fresh sandbox
// creation, which is why the current install keeps it at 0.
//
// What the factory IS used for today:
//   - Holding migration-meta.json + VMConfig payloads written by the
//     destination katamaran job, so a controller restart doesn't lose
//     the data needed for adoption.
//   - Status / debug introspection via the Status RPC.
//
// Possible future use (see docs/ROADMAP.md "Kata Sandbox Adoption";
// the Approach D factory path is currently blocked by Kata's factory
// ownership model, with Approach E as the active direction):
//   - Per-sandbox factory_endpoint annotation so kata-shim dials the
//     factory for a single pod and receives the migrated VM via
//     GetBaseVM instead of cold-booting.
//
// Adoption today runs through Approach E, not this server: the
// controller creates adoption pods with runtimeClassName
// katamaran-adopted, whose containerd shim adopts the surviving QEMU
// directly from /sys/fs/cgroup/katamaran-adopted (see
// cmd/containerd-shim-katamaran-adopted-v2). This factory stays on the
// sidelines holding migration-meta.json + VMConfig payloads for when
// the Kata-side blockers clear.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/clispec"
	"github.com/maci0/katamaran/internal/factory"
	"github.com/maci0/katamaran/internal/factory/cachepb"
	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/signalctx"
)

// recoverUnaryInterceptor catches panics in gRPC handlers, logs them with a
// stack trace, and returns Internal so the peer sees a clean error instead
// of a torn TCP connection. Without this, a single handler panic kills the
// whole factory process and the watcher goroutine with it.
func recoverUnaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			factory.RecordPanic()
			slog.Error("gRPC handler panic", "method", info.FullMethod, "panic", rec, "stack", string(debug.Stack()))
			err = status.Errorf(codes.Internal, "internal server error")
		}
	}()
	return handler(ctx, req)
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `katamaran-factory: gRPC VM cache server for Kata Containers live migration

Usage:
  katamaran-factory [flags]
  katamaran-factory probe [--listen PATH]
  katamaran-factory schema [command]
  katamaran-factory version
  katamaran-factory --version
  katamaran-factory --help

Flags:
  --listen string        Unix socket path for the gRPC server (default "/var/run/katamaran/factory.sock")
  --watch-dir string     Directory to watch for migration-meta.json files (default "/run/vc/vm/")
  --log-format string    Log output format: 'text' or 'json' (default "json")
  --log-level string     Log level: 'debug', 'info', 'warn'/'warning', or 'error' (default "info")

Other:
  -o, --output FMT       Output format: auto, text, or json [default: auto]; also -oFMT and --output=FMT. auto stays text on a pipe
  -v, --version          Show version and exit
  -h, --help             Show this help and exit

Exit codes:
  0   Clean shutdown (signal received or Quit RPC)
  1   Runtime error
  2   Argument or configuration error

Examples:
  # Run with defaults
  katamaran-factory

  # Health probe (image HEALTHCHECK): exit 0 only if the Status RPC answers
  katamaran-factory probe --listen /var/run/katamaran/factory.sock

  # Custom socket and watch directory, text logs
  katamaran-factory --listen /tmp/factory.sock --watch-dir /tmp/vms/ --log-format text
`)
}

func specDoc() clispec.Doc {
	return clispec.New("katamaran-factory", buildinfo.Version, "gRPC VM cache server for Kata Containers live migration.", []clispec.Command{{
		Name:        "serve",
		Bare:        true,
		Description: "Serve the VM cache socket. Invoked as katamaran-factory with no subcommand; the word serve is accepted as a no-op prefix. A retry is not safe.",
		Effects:     "non_idempotent",
		OutputKind:  "opaque",
		MediaType:   "text/plain",
	}, {
		Name:        "probe",
		Description: "Dial the factory Unix socket and call Status; exit 0 only on a reply, 1 otherwise. Read-only; safe to retry. Used as the image HEALTHCHECK so the probe needs no shell.",
		Effects:     "read_only",
		Cardinality: "single",
		OutputKind:  "opaque",
		MediaType:   "text/plain",
		UsageText:   probeUsageText,
	}}, clispec.Errors())
}

// gateDoc is specDoc plus the value-flag names derived from a FlagSet
// mirroring the flags the binary parses, so Gate's --output scan never
// mistakes a flag value for the output flag.
func gateDoc() clispec.Doc {
	fs := flag.NewFlagSet("katamaran-factory", flag.ContinueOnError)
	fs.String("listen", "", "")
	fs.String("watch-dir", "", "")
	fs.String("log-format", "", "")
	fs.String("log-level", "", "")
	var common buildinfo.CommonFlags
	common.Register(fs)
	doc := specDoc()
	doc.ValueFlags = clispec.ValueFlags(fs)
	return doc
}

var cliOutputMode = "auto"

// factoryCountersLogInterval bounds how often the factory logs its counters.
const factoryCountersLogInterval = 5 * time.Minute

// grpcShutdownTimeout bounds GracefulStop on shutdown: a wedged RPC
// handler that never returns would otherwise pin GracefulStop (and so
// Serve, and the socket-unlink defer in main) forever, until the
// supervisor SIGKILLs the factory. Mirrors
// httpserve.DefaultShutdownTimeout, the bound every HTTP daemon here
// shuts down within.
const grpcShutdownTimeout = 15 * time.Second

// gracefulStopper is the slice of grpc.Server the shutdown path uses,
// split out so the timeout fallback is testable without a real server.
type gracefulStopper interface {
	GracefulStop()
	Stop()
}

// stopGRPCServer drains srv gracefully, but only within timeout: past
// it, the drain is abandoned and Stop forces the remaining RPCs closed
// so shutdown (and process exit) is never pinned by one wedged handler.
// It does not wait for the abandoned GracefulStop goroutine after
// forcing Stop; the process is exiting and reaps it.
func stopGRPCServer(srv gracefulStopper, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.GracefulStop()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		slog.Warn("gRPC graceful stop timed out; forcing stop", "timeout_ms", logging.DurationMS(timeout))
		srv.Stop()
	}
}

func exitCLI(code int) {
	clispec.Finish(os.Stderr, cliOutputMode, code)
	os.Exit(code)
}

const probeUsageText = "usage: katamaran-factory probe [--listen PATH]\n\nDial the factory Unix socket and call Status; exit 0 only on a reply, 1 otherwise.\n\nFlags:\n  --listen string   Unix socket path for the gRPC server (default \"/var/run/katamaran/factory.sock\")\n"

func printProbeUsage(w io.Writer) {
	fmt.Fprint(w, probeUsageText)
}

// runProbeCLI parses `probe [--listen PATH]`; exit 0 healthy, 1 unhealthy,
// 2 usage error. Kept separate from runProbe so tests can drive the CLI.
func runProbeCLI(args []string, stdout, stderr io.Writer, reportFailure bool) int {
	fs := flag.NewFlagSet("katamaran-factory probe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	helpFlag := fs.Bool("help", false, "Show this help and exit")
	helpShort := fs.Bool("h", false, "")
	fs.Usage = func() { printProbeUsage(stderr) }
	listen := fs.String("listen", defaultListen, "Unix socket path for the gRPC server")
	if err := fs.Parse(args); err != nil {
		// flag.ErrHelp only fires for an undefined -h/--help; both are
		// defined above, but keep the path so a future flag change
		// cannot silently turn `probe --help` back into a bare exit 2
		// with no output.
		if errors.Is(err, flag.ErrHelp) {
			printProbeUsage(stdout)
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n\n", strings.Join(fs.Args(), " "))
		printProbeUsage(stderr)
		return 2
	}
	if *helpFlag || *helpShort {
		printProbeUsage(stdout)
		return 0
	}
	socket := strings.TrimSpace(*listen)
	if socket == "" {
		fmt.Fprintf(stderr, "Error: --listen must not be empty\n\n")
		printProbeUsage(stderr)
		return 2
	}
	// Match the server's absolute-path check (main below): a relative
	// probe path resolves against the probe's working directory, so a
	// HEALTHCHECK with a typo'd relative --listen can never reach the
	// absolute socket the server bound — it just reports unhealthy
	// (exit 1) forever, indistinguishable from a dead factory. A
	// relative path is a usage error (2), like a blank one.
	if !filepath.IsAbs(socket) {
		fmt.Fprintf(stderr, "Error: --listen must be an absolute path, got %q\n\n", socket)
		printProbeUsage(stderr)
		return 2
	}
	if err := runProbe(socket); err != nil {
		// Text/auto probe reports the failure itself; the json dispatch
		// stays silent here and exitCLI adds the structured envelope.
		if reportFailure {
			fmt.Fprintf(stderr, "Error: factory probe failed: %v\n", err)
		}
		return 1
	}
	return 0
}

// probeTimeout bounds the HEALTHCHECK probe so a wedged factory fails the
// check instead of hanging past the Docker --timeout.
const probeTimeout = 5 * time.Second

const defaultListen = "/var/run/katamaran/factory.sock"

// removeStaleSocket unlinks a pre-existing entry at the listen path
// before bind. Lstat first: a symlink planted by a coresident local
// user must fail closed, not be followed — os.Remove on a symlink
// unlinks the link itself (never its target), but net.Listen on the
// same path would follow it and bind through to the target, letting
// the factory's unauthenticated Quit/GetBaseVM surface be reached at
// an attacker-chosen path. Only a socket of our own may be removed;
// any other entry (regular file, directory, symlink) aborts startup.
func removeStaleSocket(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to remove non-socket entry at listen path (mode %s)", fi.Mode())
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// runProbe dials socket and calls the Status RPC, returning nil only on a
// reply. It is the exec-form HEALTHCHECK for the factory image: a stronger
// check than `test -S` (which passes on a stale socket file) and one that
// needs no shell in the runtime image.
func runProbe(socket string) error {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	dialer := func(_ context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	conn, err := grpc.NewClient("passthrough:///"+socket,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dialer))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_, err = cachepb.NewCacheServiceClient(conn).Status(ctx, &emptypb.Empty{})
	return err
}

func main() {
	mode, args, code, handled := clispec.Gate(os.Args[1:], os.Stdout, os.Stderr, "katamaran-factory", buildinfo.Version, gateDoc(), printUsage)
	cliOutputMode = mode
	if handled {
		exitCLI(code)
	}
	// probe is a real subcommand, not the word-less main command: Gate
	// leaves it in args (only the Bare serve word is stripped), so it is
	// dispatched here after -o/schema handling — `-o json probe` and
	// `probe -o json` probe identically (Gate strips -o wherever it
	// appears); it must never fall through and start the server. A usage
	// or health error here still gets the structured error envelope via
	// exitCLI in json mode; in text/auto mode runProbeCLI reports the
	// failure itself. The bare HEALTHCHECK form (`probe --listen …`)
	// therefore stays exit-code-only on success (silent) and one
	// human-readable line on failure.
	if len(args) > 0 && args[0] == "probe" {
		code := runProbeCLI(args[1:], os.Stdout, os.Stderr, mode != "json")
		if code == 0 {
			os.Exit(0)
		}
		exitCLI(code)
	}
	fs := flag.NewFlagSet("katamaran-factory", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	listen := fs.String("listen", defaultListen, "Unix socket path for the gRPC server")
	watchDir := fs.String("watch-dir", "/run/vc/vm/", "Directory to watch for migration-meta.json files")
	logFormat := fs.String("log-format", "json", "Log output format: 'text' or 'json'")
	logLevel := fs.String("log-level", "info", "Log level: 'debug', 'info', 'warn'/'warning', or 'error'")
	var common buildinfo.CommonFlags
	common.Register(fs)
	fs.Usage = func() { printUsage(os.Stderr) }

	if err := fs.Parse(args); err != nil {
		exitCLI(2)
	}
	common.Format = mode
	if code, handled := common.Act(fs, "katamaran-factory", os.Stdout, os.Stderr, printUsage); handled {
		exitCLI(code)
	}
	// TrimSpace matches katamaran-mgr's --leader-namespace check: a
	// whitespace-only path is not a usable socket/watch directory, and
	// accepting it would create a literal "  " socket that no client
	// configured with the same flag value intends to dial.
	*listen = strings.TrimSpace(*listen)
	if *listen == "" {
		fmt.Fprintf(os.Stderr, "Error: --listen must not be empty\n\n")
		printUsage(os.Stderr)
		exitCLI(2)
	}
	*watchDir = strings.TrimSpace(*watchDir)
	if *watchDir == "" {
		fmt.Fprintf(os.Stderr, "Error: --watch-dir must not be empty\n\n")
		printUsage(os.Stderr)
		exitCLI(2)
	}
	// Require absolute paths: both values are node-global paths shared
	// with kata-shim and the destination migration job, which configure
	// them absolutely (daemonset.yaml, the [factory] endpoint above).
	// A relative value resolves against this daemon's working
	// directory, so a typo'd relative --watch-dir starts healthy --
	// socket probe passes -- yet never sees a migration-meta.json,
	// and a relative --listen binds a socket no client dials.
	if !filepath.IsAbs(*listen) {
		fmt.Fprintf(os.Stderr, "Error: --listen must be an absolute path, got %q\n\n", *listen)
		printUsage(os.Stderr)
		exitCLI(2)
	}
	if !filepath.IsAbs(*watchDir) {
		fmt.Fprintf(os.Stderr, "Error: --watch-dir must be an absolute path, got %q\n\n", *watchDir)
		printUsage(os.Stderr)
		exitCLI(2)
	}

	*logFormat = logging.AsciiLower(*logFormat)
	*logLevel = logging.AsciiLower(*logLevel)

	if err := logging.SetupLogger(os.Stderr, *logFormat, *logLevel, "katamaran-factory"); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n\n", err)
		printUsage(os.Stderr)
		exitCLI(2)
	}

	socketDir := filepath.Dir(*listen)
	// 0750, not 0755: the socket is 0600, but a world-traversable
	// directory still lets every local uid probe its presence. This
	// mirrors Dockerfile.factory's socket-dir pin for the case where
	// the binary creates the directory itself (custom --listen).
	if err := os.MkdirAll(socketDir, 0o750); err != nil {
		fail(fmt.Errorf("creating socket directory %s: %w", socketDir, err))
	}

	if err := removeStaleSocket(*listen); err != nil {
		fail(fmt.Errorf("removing stale socket %s: %w", *listen, err))
	}

	// Bind under a restrictive umask so the socket is never
	// world-connectable, not even in the window before the post-bind
	// Chmod runs: the factory's Quit RPC and GetBaseVM are
	// unauthenticated, and any connecting peer could shut the factory
	// down or drain a queued migrated VM. The Chmod below still pins
	// 0600 independent of the caller's umask.
	var lis net.Listener
	err := withRestrictiveUmask(func() error {
		var listenErr error
		lis, listenErr = net.Listen("unix", *listen)
		return listenErr
	})
	if err != nil {
		fail(fmt.Errorf("listen on %s: %w", *listen, err))
	}
	if err := os.Chmod(*listen, 0o600); err != nil {
		_ = lis.Close()
		_ = os.Remove(*listen)
		fail(fmt.Errorf("chmod socket %s: %w", *listen, err))
	}
	// Unlink the socket file on exit: net.Listen on a unix socket leaves
	// the path on disk when the listener closes, so a factory that
	// exits (signal, Quit RPC) otherwise strands a stale socket entry
	// in the socket dir for every start/stop cycle on a long-lived
	// node. A supervisor restart rebinds via removeStaleSocket either
	// way; this keeps clean shutdowns from accumulating dead entries
	// (and from a stale entry being mistaken for a live factory).
	defer func() {
		if err := os.Remove(*listen); err != nil && !os.IsNotExist(err) {
			slog.Warn("katamaran-factory: removing socket on exit failed", "path", *listen, "error", err)
		}
	}()

	srv := factory.NewServer()

	ctx, stop := signalctx.Notify()
	defer stop()

	// Kata stages per-sandbox state (persist.json) in the sbs dir, the
	// sibling of the watch dir; see sbSiblingDir.
	sbsDir := sbSiblingDir(*watchDir)
	factory.LoadVMConfigFromNode(ctx, srv, sbsDir)
	// Every RPC takes an Empty request and replies are bounded by the
	// 1MiB migration-meta cap, so the gRPC defaults (4MiB recv) only let a
	// local socket peer waste memory re-sending oversized frames. Cap both
	// directions at that meta bound.
	grpcServer := grpc.NewServer(
		grpc.UnaryInterceptor(recoverUnaryInterceptor),
		grpc.MaxRecvMsgSize(1<<20),
		grpc.MaxSendMsgSize(1<<20),
	)
	cachepb.RegisterCacheServiceServer(grpcServer, srv)

	watcher := factory.NewWatcher(*watchDir, srv)
	go watcher.Run(ctx)
	// Periodic counters line: the factory has no /metrics endpoint, so
	// without this its counters are visible only at shutdown. An operator
	// investigating "adoption never offered" mid-incident needs the
	// offered/dropped/scan-error counts now, not after a restart.
	go func() {
		ticker := time.NewTicker(factoryCountersLogInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				offered, served, dropped, expired, emptyQueue, configMisses, scanErrors, scanPanics, panics, factoryErrors := factory.CountersSnapshot()
				slog.Info("katamaran-factory counters",
					"vm_offered", offered,
					"vm_served", served,
					"vm_dropped", dropped,
					"vm_expired", expired,
					"vm_empty_queue", emptyQueue,
					"vmconfig_unavailable", configMisses,
					"watch_scan_errors", scanErrors,
					"watch_scan_panics", scanPanics,
					"panics_total", panics,
					"factory_errors_total", factoryErrors)
			}
		}
	}()

	// Shut down the gRPC server when the context is cancelled or Quit
	// is called via gRPC.
	go func() {
		select {
		case <-ctx.Done():
		case <-srv.QuitCh():
		}
		slog.Info("Shutting down gRPC server")
		stopGRPCServer(grpcServer, grpcShutdownTimeout)
	}()

	slog.Info("katamaran-factory starting",
		"version", buildinfo.Version,
		"listen", *listen,
		"watch_dir", *watchDir,
	)

	if err := grpcServer.Serve(lis); err != nil {
		fail(fmt.Errorf("gRPC server: %w", err))
	}

	// The factory has no metrics endpoint (Unix-socket gRPC only), so this
	// shutdown line and the periodic counters line above are the places
	// its adoption counters reach an operator. Without them the expvar
	// counters die with the process and a factory that dropped every offer
	// or went blind to scan errors looks identical to a healthy idle one.
	offered, served, dropped, expired, emptyQueue, configMisses, scanErrors, scanPanics, panics, factoryErrors := factory.CountersSnapshot()
	slog.Info("katamaran-factory shut down",
		"vm_offered", offered,
		"vm_served", served,
		"vm_dropped", dropped,
		"vm_expired", expired,
		"vm_empty_queue", emptyQueue,
		"vmconfig_unavailable", configMisses,
		"watch_scan_errors", scanErrors,
		"watch_scan_panics", scanPanics,
		"panics_total", panics,
		"factory_errors_total", factoryErrors)
}

// sbSiblingDir derives the Kata sbs dir from the watch dir: the sibling
// of watchDir ("/run/vc/vm/" and "/run/vc/sbs" by default). Clean before
// Dir so a root or separator-terminated watch dir still yields an
// absolute sibling ("/sbs"), not a working-directory-relative "sbs".
func sbSiblingDir(watchDir string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(watchDir)), "sbs")
}

func fail(err error) {
	// Log through slog (stderr in every format) so a fatal factory error
	// joins the structured stream operators grep, not only a bare
	// fmt line that aggregators parse as unstructured text.
	slog.Error("katamaran-factory fatal", "error", err)
	fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	exitCLI(1)
}
