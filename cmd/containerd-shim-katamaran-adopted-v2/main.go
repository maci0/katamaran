// containerd-shim-katamaran-adopted-v2 is the containerd v2 shim that
// adopts a migrated QEMU process into a Kubernetes-managed Pod. See
// docs/ROADMAP.md "Kata Sandbox Adoption → Approach E" for the full
// design context.
//
// Containerd shim v2 lifecycle handled here:
//
//  1. Containerd invokes the shim binary with a `start` subcommand,
//     bundle dir cwd, and env containing the publisher socket etc.
//     The shim daemonizes (fork+exec self with no `start` arg),
//     binds /run/containerd/s/<random>.sock as a ttrpc server, and
//     prints "unix://<path>" (no trailing newline) to stdout. Parent exits 0.
//  2. Containerd connects to that ttrpc socket and calls the
//     TTRPCTaskService methods. The shim looks up the surviving
//     migrated QEMU pid (Approach E step 1 wrote it into
//     /sys/fs/cgroup/katamaran-adopted/<sandbox-id>/cgroup.procs)
//     and answers RPCs against that pid.
//  3. The shim serves until containerd calls the Shutdown RPC, which
//     closes shutdownCh and stops the ttrpc server. QEMU exit and
//     Delete only update task state (exit code, cgroup cleanup); they
//     do not stop the server.
//
// Adoption-specific contract:
//
//   - The pod's runtimeClassName MUST be `katamaran-adopted` (see
//     config/crd/runtimeclass-adopted.yaml).
//   - The pod's metadata.annotations MUST contain
//     `katamaran.io/adopted-sandbox-id` pointing at the sandbox id
//     the destination katamaran job wrote (defaults to
//     `katamaran-dest`, the well-known sandbox id from the dest job
//     template).
//   - katamaran-mgr's createAdoptionPod is responsible for stamping
//     both fields on the adoption pod.
//
// If no surviving QEMU is found in the configured cgroup, Create
// returns an error so containerd surfaces a clear failure
// instead of silently cold-booting a fresh VM.
//go:build linux

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	taskAPIv2 "github.com/containerd/containerd/api/runtime/task/v2"
	taskAPI "github.com/containerd/containerd/api/runtime/task/v3"
	taskTypes "github.com/containerd/containerd/api/types/task"
	"github.com/containerd/ttrpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/maci0/katamaran/internal/adopt"
	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/logging"
)

const (
	// adoptedCgroupRoot is where Approach E step 1's surviveContainerExit
	// (internal/migration/dest.go) writes the migrated QEMU + its KVM
	// helper kernel threads. Defined once in internal/adopt so the writer
	// and this reader cannot drift.
	adoptedCgroupRoot = adopt.CgroupRoot

	// shimSocketDir is the well-known location containerd uses for
	// shim ttrpc sockets.
	shimSocketDir = "/run/containerd/s"

	// adoptedSandboxAnnotation lets the controller pin which sandbox
	// id (under adoptedCgroupRoot) this pod adopts. Defaults to
	// adopt.DefaultSandboxID (the dest job template's well-known name)
	// when absent.
	adoptedSandboxAnnotation = adopt.SandboxIDAnnotation

	defaultAdoptedSandboxID = adopt.DefaultSandboxID

	// shimLogPath is where the shim writes operational logs since it
	// must not pollute stdout (containerd parses stdout for the ttrpc
	// address on the start command). The log dir is 0750 and the file
	// 0600: the log carries argv (including QEMU cmdline paths) and
	// operational detail a node-local unprivileged uid has no business
	// reading, mirroring the factory socket's owner-only posture.
	shimLogPath = "/var/log/katamaran-shim/shim.log"

	shimLogMaxBytes = 32 << 20

	// watchExitPollInterval is how often watchExit polls /proc/<pid> for
	// the adopted QEMU's exit.
	watchExitPollInterval = time.Second
)

// shimLogClock stamps every shim log line. Production is time.Now (nil
// here, same shape as adoptedTaskService.now); a scripted replay
// substitutes a fixed reading so the same RPC sequence logs
// byte-identically instead of depending on the wall clock (and, through
// it, on host load). The pid in the prefix is host identity, not
// simulated time: it stays os.Getpid.
var shimLogClock func() time.Time

// shimLogTime returns the shim log clock reading (time.Now unless a
// replay script substituted shimLogClock).
func shimLogTime() time.Time {
	if shimLogClock != nil {
		return shimLogClock()
	}
	return time.Now()
}

func main() {
	// Human probe before any log setup: --help/--version on stdout, exit 0,
	// no log-file errors on stderr. Only a lone flag counts, so
	// `start --help` still reaches runStart untouched.
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "--help", "-h", "help":
			if len(os.Args) != 2 {
				fmt.Fprintf(os.Stderr, "Error: unexpected arguments: %s\n", strings.Join(os.Args[2:], " "))
				os.Exit(2)
			}
			fmt.Fprintf(os.Stdout, "Usage: containerd-shim-katamaran-adopted-v2 [start|delete]\n\ncontainerd shim v2 for katamaran-adopted pods. Invoked by containerd as `start` or `delete`; the only other supported invocation is this help/version probe. No schema or -o/--output: this is not a user CLI.\n\nOptions:\n  -h, --help       Show this help and exit\n  -v, --version    Show version and exit\n")
			os.Exit(0)
		case "--version", "-v", "version":
			if len(os.Args) != 2 {
				fmt.Fprintf(os.Stderr, "Error: unexpected arguments: %s\n", strings.Join(os.Args[2:], " "))
				os.Exit(2)
			}
			fmt.Fprintf(os.Stdout, "containerd-shim-katamaran-adopted-v2 %s\n", buildinfo.Version)
			os.Exit(0)
		}
	}
	// Default the log sink to stderr so the shim is never blind: containerd
	// captures shim stderr into its own logs. stdout must stay clean (the
	// start command writes the ttrpc address there). Prefer the on-disk log
	// when its directory can be created and the file opened; otherwise fall
	// back to stderr instead of silently dropping every log line.
	var logw *os.File = os.Stderr
	if err := os.MkdirAll(filepath.Dir(shimLogPath), 0o750); err != nil {
		fmt.Fprintf(os.Stderr, "katamaran-adopted shim: cannot create log dir %s: %v; logging to stderr\n", filepath.Dir(shimLogPath), err)
	} else {
		logf, err := os.OpenFile(shimLogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			fmt.Fprintf(os.Stderr, "katamaran-adopted shim: cannot open log file %s: %v; logging to stderr\n", shimLogPath, err)
		} else if err := logf.Chmod(0o600); err != nil {
			// A pre-existing shim.log keeps whatever mode it was created
			// with (OpenFile's perm applies only on create); pin it so an
			// upgrade from a world-readable log does not stay readable.
			fmt.Fprintf(os.Stderr, "katamaran-adopted shim: cannot chmod log file %s: %v; logging to stderr\n", shimLogPath, err)
			_ = logf.Close()
		} else {
			defer func() { _ = logf.Close() }()
			logw = logf
		}
	}
	logFn := func(format string, args ...any) {
		logBuf := []byte(fmt.Sprintf("%s [%d] ", shimLogTime().UTC().Format(time.RFC3339Nano), os.Getpid()))
		logBuf = append(logBuf, fmt.Sprintf(format, args...)...)
		logBuf = append(logBuf, '\n')
		if err := writeShimLog(logw, shimLogMaxBytes, logBuf); err != nil {
			fmt.Fprintf(os.Stderr, "katamaran-adopted shim: log write failed: %v\n%s", err, logBuf)
		}
	}
	logFn("invoked argv=%v", os.Args)

	// Containerd invokes the shim multiple times during a container's
	// lifecycle. The first invocation is `start`; subsequent
	// invocations may be `delete`. Anything else means we are the
	// daemonized child started by our own `start` handler: fall
	// through to the ttrpc server loop.
	cmd := ""
	for i, arg := range os.Args {
		if arg == "start" || arg == "delete" {
			cmd = arg
			os.Args = append(os.Args[:i], os.Args[i+1:]...)
			break
		}
	}

	switch cmd {
	case "start":
		if err := runStart(logFn); err != nil {
			logFn("start: %v", err)
			fmt.Fprintf(os.Stderr, "katamaran-adopted shim start: %v\n", err)
			os.Exit(1)
		}
	case "delete":
		if err := runDelete(logFn); err != nil {
			logFn("delete: %v", err)
			fmt.Fprintf(os.Stderr, "katamaran-adopted shim delete: %v\n", err)
			os.Exit(1)
		}
	default:
		// Daemonized server invocation. Re-exec with no command, bind
		// the inherited socket fd, and serve until shutdown.
		if err := runServer(logFn); err != nil {
			logFn("server: %v", err)
			fmt.Fprintf(os.Stderr, "katamaran-adopted shim server: %v\n", err)
			os.Exit(1)
		}
	}
}

// runStart fork+execs this binary with no `start` argument and the
// listening socket on fd 3, then prints the ttrpc address to stdout
// and exits. Containerd reads the address from stdout to know where
// the shim's ttrpc server is reachable.
func runStart(logFn func(format string, args ...any)) error {
	if err := os.MkdirAll(shimSocketDir, 0o755); err != nil {
		return fmt.Errorf("mkdir socket dir: %w", err)
	}
	// Random suffix, not the wall clock: a backward NTP step can repeat a
	// UnixNano value (colliding with a live socket of the same pid after a
	// pid wrap), and a monotonic-derived value is predictable to any local
	// process probing for the control socket.
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("socket nonce: %w", err)
	}
	socketPath := filepath.Join(shimSocketDir, fmt.Sprintf("katamaran-%d-%s.sock", os.Getpid(), hex.EncodeToString(nonce[:])))
	addr, err := net.ResolveUnixAddr("unix", socketPath)
	if err != nil {
		return fmt.Errorf("resolve unix addr: %w", err)
	}
	// Bind under a restrictive umask so the socket is never
	// world-connectable, not even before the post-bind Chmod runs: the
	// ttrpc surface can Kill/Delete the adopted VM, so no other local
	// uid may connect during that window either.
	oldUmask := syscall.Umask(0o077)
	listener, err := net.ListenUnix("unix", addr)
	syscall.Umask(oldUmask)
	if err != nil {
		return fmt.Errorf("listen %s: %w", socketPath, err)
	}
	// Root-only socket: the ttrpc surface can Kill/Delete the adopted VM,
	// so no other local uid may connect (mirrors the factory socket).
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(socketPath)
		return fmt.Errorf("chmod socket %s: %w", socketPath, err)
	}
	// The bound socket file must outlive the parent's listener handle (the
	// child serves on it), so auto-unlink-on-close is disabled here. The
	// child owns cleanup: it receives the path via KATAMARAN_SHIM_SOCKET_PATH
	// and removes the file when its ttrpc server shuts down (runServer).
	// Every parent-side failure path below that has not yet started the
	// child unlinks the file itself, so a failed `start` cannot strand a
	// stale socket in /run/containerd/s.
	listener.SetUnlinkOnClose(false)
	listenerFile, err := listener.File()
	if err != nil {
		_ = listener.Close()
		_ = os.Remove(socketPath)
		return fmt.Errorf("listener file: %w", err)
	}
	defer func() { _ = listenerFile.Close() }()

	// Re-exec self without the `start` arg. The listener fd becomes
	// fd 3 in the child via ExtraFiles. The child knows to use it
	// because we set the env var below.
	exe, err := os.Executable()
	if err != nil {
		_ = listener.Close()
		_ = os.Remove(socketPath) // no child exists yet; nobody owns the file
		return fmt.Errorf("executable: %w", err)
	}
	childArgs := os.Args[1:] // start was already removed from os.Args
	child := exec.Command(exe, childArgs...)
	child.ExtraFiles = []*os.File{listenerFile}
	child.Env = append(os.Environ(),
		"KATAMARAN_SHIM_LISTENER_FD=3",
		"KATAMARAN_SHIM_SOCKET_PATH="+socketPath)
	// Detach from parent's process group so we survive containerd's
	// reaping of the start-command child.
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := child.Start(); err != nil {
		_ = os.Remove(socketPath) // no child exists yet; nobody owns the file
		return fmt.Errorf("fork child: %w", err)
	}
	logFn("daemonized child pid=%d listening at unix://%s", child.Process.Pid, socketPath)

	// Containerd expects the shim's ttrpc address on stdout for the
	// start command. Single line, "unix://<path>".
	if _, err := fmt.Fprintf(os.Stdout, "unix://%s", socketPath); err != nil {
		// Containerd closed our pipe: it will never learn the address, so
		// the detached child would serve ttrpc forever on an address nobody
		// recorded (and each start retry would orphan another shim). Tear
		// the child down and remove the socket file.
		if killErr := child.Process.Kill(); killErr != nil {
			logFn("start: failed to kill orphaned child pid=%d: %v", child.Process.Pid, killErr)
		}
		_, _ = child.Process.Wait()
		_ = os.Remove(socketPath)
		return fmt.Errorf("write address to stdout: %w", err)
	}
	// Release the parent's reference to the listener so only the
	// child holds it.
	_ = listener.Close()
	return nil
}

// runDelete handles containerd's `delete` command, which is called
// after the task ends to give the shim a chance to clean up the
// bundle dir. With Approach E, the QEMU and its surviving cgroup
// outlive the pod by design: Delete only removes shim-local state
// (none yet).
func runDelete(logFn func(format string, args ...any)) error {
	return runDeleteWithClock(logFn, time.Now)
}

// runDeleteWithClock is runDelete on an injected clock, for scripted
// replays that read back the DeleteResponse ExitedAt stamp. A nil
// clock means time.Now.
func runDeleteWithClock(logFn func(format string, args ...any), clock func() time.Time) error {
	if clock == nil {
		clock = time.Now
	}
	logFn("delete: noop (QEMU + cgroup intentionally outlive the pod)")
	// Containerd reads a DeleteResponse from stdout for the delete
	// command. Empty exit info is fine.
	resp := &taskAPI.DeleteResponse{
		ExitedAt: timestamppb.New(clock()),
	}
	data, err := proto.Marshal(resp)
	if err != nil {
		return fmt.Errorf("marshal DeleteResponse: %w", err)
	}
	if _, err := os.Stdout.Write(data); err != nil {
		return fmt.Errorf("write DeleteResponse: %w", err)
	}
	return nil
}

// runServer is the ttrpc server loop. The listening socket was passed
// in by runStart as fd 3 (per KATAMARAN_SHIM_LISTENER_FD env), and the
// bound socket file's path via KATAMARAN_SHIM_SOCKET_PATH (removed on
// exit so repeated adoptions don't accumulate stale .sock files in
// /run/containerd/s).
func runServer(logFn func(format string, args ...any)) error {
	if v := os.Getenv("KATAMARAN_SHIM_LISTENER_FD"); v != "3" {
		return fmt.Errorf("invoked without start/delete and KATAMARAN_SHIM_LISTENER_FD=%q (want \"3\"); refusing to run", v)
	}
	socketPath, err := validatedShimSocketPath(os.Getenv("KATAMARAN_SHIM_SOCKET_PATH"))
	if err != nil {
		return err
	}
	defer removeShimSocket(socketPath, logFn)
	f := os.NewFile(3, "ttrpc-listener")
	if f == nil {
		return errors.New("listener fd 3 not present")
	}
	defer func() { _ = f.Close() }()
	listener, err := net.FileListener(f)
	if err != nil {
		return fmt.Errorf("FileListener: %w", err)
	}
	srv, err := ttrpc.NewServer()
	if err != nil {
		// Nothing has claimed the listener yet, so no other path closes it.
		_ = listener.Close()
		return fmt.Errorf("ttrpc.NewServer: %w", err)
	}
	taskSvc := newAdoptedTaskService(logFn)
	taskAPI.RegisterTTRPCTaskService(srv, taskSvc)
	// Containerd 2.2.x dispatches by default to the v2.Task service
	// (`service containerd.task.v2.Task`), not v3. Register both so the
	// shim works regardless of which API the host containerd happens to
	// pick. The v2 wrapper just adapts the request/response types: the
	// adoption logic lives in adoptedTaskService and is shared.
	taskAPIv2.RegisterTTRPCTaskService(srv, &v2Adapter{inner: taskSvc})
	logFn("ttrpc server starting")

	// FileListener dup'd fd 3 into listener; the os.File wrapper is now
	// redundant. Close it so the inherited fd does not stay open for the
	// shim's whole life alongside the listener (and outlive it on the
	// NewServer-failure path, where the deferred Close was the only
	// closer but the dup'd listener was closed explicitly).
	_ = f.Close()

	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		// A panic inside any ttrpc handler would otherwise take down the whole
		// shim process, losing the adopted VM's control plane while QEMU keeps
		// running. Recover per-goroutine and log the stack.
		defer func() {
			if rec := recover(); rec != nil {
				logFn("ttrpc Serve panic: %v\n%s", rec, debug.Stack())
			}
		}()
		if err := srv.Serve(context.Background(), listener); err != nil && !errors.Is(err, ttrpc.ErrServerClosed) {
			logFn("ttrpc Serve: %v", err)
		}
	}()

	// Block until Shutdown is called by containerd.
	<-taskSvc.shutdownCh
	logFn("shutdown received; closing ttrpc server")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		// A hung ttrpc client during teardown surfaces here; log it so a
		// dirty shutdown is distinguishable from a clean drain in shim.log.
		logFn("server: shutdown did not drain cleanly within %s: %v", 5*time.Second, err)
	}
	// Join the Serve goroutine before returning: it owns the dup'd
	// listener fd, so returning first would exit with that fd still
	// open (and, if the process were ever reused, keep the socket
	// bound after runServer reports shutdown done). Shutdown closes
	// the listener, so Serve returns promptly; the bound only guards
	// a Serve that ignores its listener close.
	serveTimer := time.NewTimer(5 * time.Second)
	select {
	case <-serveDone:
		serveTimer.Stop()
	case <-serveTimer.C:
		logFn("server: ttrpc Serve did not return within 5s of shutdown")
	}
	return nil
}

var shimLogMu sync.Mutex

func writeShimLog(f *os.File, maxBytes int64, record []byte) (err error) {
	shimLogMu.Lock()
	defer shimLogMu.Unlock()
	if f == os.Stderr {
		_, err = writeFull(f, record)
		return err
	}
	if maxBytes <= 0 {
		return errors.New("log size bound must be positive")
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, syscall.Flock(int(f.Fd()), syscall.LOCK_UN))
	}()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	// Sanitize before trimming: U+FFFD is 3 bytes against 1 for a bad
	// byte, so trimming first and sanitizing after can expand the kept
	// window past maxBytes (and 0xFF passes RuneStart, so the partial-head
	// drop does not catch it). Sanitizing first, then keeping the last
	// maxBytes and dropping any partial head rune, yields a record that
	// is both valid UTF-8 and within the bound. boundLogRecord also
	// re-applies the bound after any residual invalid bytes (e.g. a lone
	// bad byte from a child diagnostic) it expands while trimming, so the
	// stored record stays valid UTF-8 without exceeding maxBytes.
	if !utf8.Valid(record) {
		record = []byte(logging.SanitizeUTF8(string(record)))
	}
	// Enforce the bound last. The cut can land inside a multi-byte
	// sequence, leaving the kept window starting on a continuation byte
	// (or a lead byte whose continuation was cut off); drop the partial
	// head, re-sanitize any remainder, and repeat until within bound so
	// shim.log stays decodable and bounded.
	for int64(len(record)) > maxBytes {
		record = record[int64(len(record))-maxBytes:]
		for len(record) > 0 && !utf8.RuneStart(record[0]) {
			record = record[1:]
		}
		if !utf8.Valid(record) {
			record = []byte(logging.SanitizeUTF8(string(record)))
		}
	}
	// Residual invalid bytes (e.g. a lone \xff from a child diagnostic)
	// would make the whole file fail utf8.Valid for any reader. Replace
	// them with U+FFFD, preserving the valid suffix, then re-apply the
	// byte bound: U+FFFD is 3 bytes against 1 for a bad byte, so the
	// cleaned record can exceed maxBytes.
	if !utf8.Valid(record) {
		record = []byte(logging.SanitizeUTF8(string(record)))
	}
	// Sanitizing can expand the record past maxBytes (1 bad byte ->
	// 3-byte U+FFFD), on either path above: the over-long branch
	// sanitizes after its trim, so the result is valid but over bound;
	// this branch sanitizes a within-bound record into an over-bound
	// one. Re-trim to the bound keeping the tail on a rune boundary: a
	// valid U+FFFD head is a RuneStart, so a continuation-drop alone
	// never fires and the record would stay over bound.
	for len(record) > 0 && int64(len(record)) > maxBytes {
		_, size := utf8.DecodeRune(record)
		if size <= 0 {
			size = 1
		}
		record = record[size:]
	}
	record = boundLogRecord(record, maxBytes)
	if fi.Size() > maxBytes-int64(len(record)) {
		if err = f.Truncate(0); err != nil {
			return err
		}
	}
	_, err = writeFull(f, record)
	return err
}

// boundLogRecord trims record to its last maxBytes bytes. The cut can
// land inside a multi-byte sequence or a grapheme cluster; drop the
// partial head cluster so the log stays decodable and no combining
// mark or ZWJ tail is orphaned at the head. Invalid bytes expand to
// U+FFFD (3 bytes), so the trim recurses until the bound holds.
func boundLogRecord(record []byte, maxBytes int64) []byte {
	if int64(len(record)) > maxBytes {
		record = record[int64(len(record))-maxBytes:]
		for len(record) > 0 && !utf8.RuneStart(record[0]) {
			record = record[1:]
		}
		if !utf8.Valid(record) {
			record = []byte(logging.SanitizeUTF8(string(record)))
			record = boundLogRecord(record, maxBytes)
		} else {
			// Drop a leading cluster fragment: a record starting
			// mid-cluster (continuation dropped above, but the base
			// of a combining/ZWJ sequence may still lead) keeps only
			// whole clusters. Advance past the first cluster when
			// its continuation straddles the cut is not detectable
			// from the tail alone; instead drop leading combining
			// marks / modifiers / joiners whose base was cut away.
			record = dropLeadingClusterFragment(string(record))
		}
	}
	return record
}

// dropLeadingClusterFragment removes leading runes that only make sense
// attached to a base that a byte-cap cut removed: combining marks,
// variation selectors, emoji modifiers, ZWJ and the rune after it.
func dropLeadingClusterFragment(s string) []byte {
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && size <= 1 {
			break
		}
		if !logging.IsClusterContinuation(r) && r != 0x200d {
			break
		}
		s = s[size:]
		if r == 0x200d && len(s) > 0 {
			_, sz := utf8.DecodeRuneInString(s)
			if sz > 0 {
				s = s[sz:]
			}
		}
	}
	return []byte(s)
}

// writeFull writes p and reports a short write as io.ErrShortWrite. A
// truncated shim log record is a silent loss of the very output an operator
// uses to diagnose an adoption, so it must surface on the fallback path.
func writeFull(f *os.File, p []byte) (int, error) {
	n, err := f.Write(p)
	if err == nil && n < len(p) {
		return n, io.ErrShortWrite
	}
	return n, err
}

// removeShimSocket unlinks the ttrpc socket file the shim's server was
// bound to. Best-effort: ENOENT is success (already gone), anything else
// is logged so a node operator can see why /run/containerd/s is
// accumulating stale katamaran sockets. Empty path (env var unset, e.g.
// when the child was started by an older parent) is a no-op.
func removeShimSocket(socketPath string, logFn func(format string, args ...any)) {
	if socketPath == "" {
		return
	}
	if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
		logFn("server: failed to remove shim socket %s: %v", socketPath, err)
		return
	}
	logFn("server: removed shim socket %s", socketPath)
}

// adoptedTaskService implements TTRPCTaskService for an adoption pod.
// All interesting state is the QEMU pid we located on Create.
type adoptedTaskService struct {
	logFn func(format string, args ...any)
	// now stamps startedAt/exitedAt. Production is time.Now; a replay
	// substitutes a scripted clock so the same RPC sequence emits
	// byte-identical State/Wait/Delete ExitedAt values. Nil means
	// time.Now (zero-value services in tests keep working).
	now          func() time.Time
	mu           sync.Mutex
	id           string
	qemuPid      int
	startedAt    time.Time
	exitedAt     time.Time
	exitCode     uint32
	exited       bool
	watchStarted bool // guards watchExit against duplicate/concurrent Start RPCs
	shutdownCh   chan struct{}
	shutdownOnce sync.Once
	waiters      []chan struct{}
}

func newAdoptedTaskService(logFn func(format string, args ...any)) *adoptedTaskService {
	return &adoptedTaskService{
		logFn:      logFn,
		now:        time.Now,
		shutdownCh: make(chan struct{}),
	}
}

// exitedAtStamp renders an exit stamp for a task-API response. A task
// that has not exited has no exit instant: a zero stamp would report
// year 1, which consumers read as a real (sortably ancient) exit
// time, so the pre-exit shape is a nil timestamp instead. Once
// exited, the recorded stamp is returned unchanged.
func exitedAtStamp(at time.Time, exited bool) *timestamppb.Timestamp {
	if !exited {
		return nil
	}
	return timestamppb.New(at)
}

// clockOrReal returns the service clock reading (time.Now unless a
// replay script substituted one).
func (s *adoptedTaskService) clockOrReal() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Create looks up the surviving QEMU and answers with its pid. The
// CreateTaskRequest's Bundle field holds the OCI bundle dir whose
// config.json carries the pod annotations, so we read the
// adoptedSandboxAnnotation from there.
func (s *adoptedTaskService) Create(_ context.Context, req *taskAPI.CreateTaskRequest) (*taskAPI.CreateTaskResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A retried Create for the task this shim already adopted is a
	// duplicate delivery (containerd may retry after a lost response),
	// not a new adoption: answer from the recorded state. Re-running
	// the lookup would reset startedAt and, worse, resurrect an exited
	// task as RUNNING (exited stays set but a concurrent Start-arming
	// watcher can re-report it), and a Create carrying a different task
	// ID must never silently rebind this shim to another sandbox's QEMU.
	if s.qemuPid != 0 {
		if req.ID == s.id && !s.exited {
			s.logFn("Create: id=%s already adopted pid=%d, returning recorded pid", req.ID, s.qemuPid)
			return &taskAPI.CreateTaskResponse{Pid: uint32(s.qemuPid)}, nil
		}
		return nil, fmt.Errorf("Create for task %q on shim already holding task %q (pid %d, exited=%v)", req.ID, s.id, s.qemuPid, s.exited)
	}
	s.id = req.ID
	sandboxID, err := readAdoptedSandboxID(req.Bundle)
	if err != nil {
		s.logFn("Create: reading adopted-sandbox-id from bundle %q: %v", req.Bundle, err)
		return nil, fmt.Errorf("resolving adopted sandbox id: %w", err)
	}
	if sandboxID == "" {
		sandboxID = defaultAdoptedSandboxID
	}
	// The sandbox id is interpolated into a cgroup filesystem path
	// (adoptedCgroupRoot/<id>/cgroup.procs). It originates from the pod's
	// OCI config.json annotation, which is controllable by anyone who can
	// create a pod with runtimeClassName=katamaran-adopted, a broader set
	// than katamaran-mgr. Reject anything but a single safe path component
	// so a crafted annotation cannot traverse out of adoptedCgroupRoot and
	// make the shim adopt (and later signal/kill) an arbitrary qemu-system
	// process on the node.
	if !adopt.ValidSandboxID(sandboxID) {
		s.logFn("Create: rejecting unsafe adopted-sandbox-id=%q", sandboxID)
		return nil, fmt.Errorf("invalid adopted-sandbox-id %q", sandboxID)
	}
	pid, err := lookupAdoptedQEMUPid(sandboxID)
	if err != nil {
		s.logFn("Create: no surviving QEMU for sandbox=%s: %v", sandboxID, err)
		return nil, fmt.Errorf("no surviving migrated QEMU at %s/%s: %w", adoptedCgroupRoot, sandboxID, err)
	}
	s.qemuPid = pid
	s.startedAt = s.clockOrReal()
	s.logFn("Create: id=%s sandbox=%s adopted_qemu_pid=%d", req.ID, sandboxID, pid)
	return &taskAPI.CreateTaskResponse{Pid: uint32(pid)}, nil
}

// Start transitions the adopted task to running. With Approach E the
// VM is already running (RESUME fired on the dest binary); Start is a
// no-op other than recording the timestamp and kicking off the wait
// goroutine that signals exit.
func (s *adoptedTaskService) Start(_ context.Context, _ *taskAPI.StartRequest) (*taskAPI.StartResponse, error) {
	s.mu.Lock()
	pid := s.qemuPid
	if pid == 0 {
		s.mu.Unlock()
		return nil, errors.New("Start before Create")
	}
	// ttrpc dispatches handlers concurrently; arm the exit watcher exactly
	// once so duplicate/concurrent Start calls don't leak /proc-polling
	// goroutines.
	armWatch := !s.watchStarted
	s.watchStarted = true
	s.mu.Unlock()
	if armWatch {
		go s.watchExit()
	}
	s.logFn("Start: pid=%d (already running, watch goroutine armed)", pid)
	return &taskAPI.StartResponse{Pid: uint32(pid)}, nil
}

// State reports whether the adopted QEMU is alive.
func (s *adoptedTaskService) State(_ context.Context, _ *taskAPI.StateRequest) (*taskAPI.StateResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := taskTypes.Status_RUNNING
	if s.exited {
		status = taskTypes.Status_STOPPED
	}
	return &taskAPI.StateResponse{
		ID:         s.id,
		Pid:        uint32(s.qemuPid),
		Status:     status,
		ExitStatus: s.exitCode,
		ExitedAt:   exitedAtStamp(s.exitedAt, s.exited),
	}, nil
}

// Wait blocks until the adopted QEMU exits.
func (s *adoptedTaskService) Wait(ctx context.Context, _ *taskAPI.WaitRequest) (*taskAPI.WaitResponse, error) {
	s.mu.Lock()
	if s.exited {
		exitCode := s.exitCode
		exitedAt := s.exitedAt
		s.mu.Unlock()
		return &taskAPI.WaitResponse{ExitStatus: exitCode, ExitedAt: timestamppb.New(exitedAt)}, nil
	}
	ch := make(chan struct{})
	s.waiters = append(s.waiters, ch)
	s.mu.Unlock()
	select {
	case <-ch:
		s.mu.Lock()
		defer s.mu.Unlock()
		return &taskAPI.WaitResponse{ExitStatus: s.exitCode, ExitedAt: timestamppb.New(s.exitedAt)}, nil
	case <-ctx.Done():
		// Caller gave up: drop our channel from the waiters slice so it does
		// not accumulate (and get closed) on every future exit.
		s.mu.Lock()
		s.waiters = slices.DeleteFunc(s.waiters, func(c chan struct{}) bool { return c == ch })
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

// Kill sends a signal to the adopted QEMU. SIGTERM/SIGKILL are
// honoured; everything else is best-effort but delivery failures are
// still reported so containerd does not mistake a failed kill for a
// delivered signal (e.g. EPERM on SIGKILL would otherwise leave the VM
// running while pod deletion waits forever for an exit).
// ESRCH is success: the process is already gone, which is the state the
// caller asked for.
func (s *adoptedTaskService) Kill(_ context.Context, req *taskAPI.KillRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	pid := s.qemuPid
	s.mu.Unlock()
	if pid == 0 {
		return &emptypb.Empty{}, nil
	}
	// Signal the process group (-pid), not the pid alone: adopted QEMU
	// is a session leader (setsid on spawn) and forks helpers (virtiofsd,
	// vhost-user, chardev backends) whose sockets/fds keep the sandbox
	// alive after QEMU dies. A pid-only kill orphans them per Delete.
	// A negative ESRCH (no such group) falls back to the pid so a QEMU
	// adopted from a foreign spawn without its own group still dies.
	err := syscall.Kill(-pid, syscall.Signal(req.Signal))
	if err != nil && errors.Is(err, syscall.ESRCH) {
		err = syscall.Kill(pid, syscall.Signal(req.Signal))
	}
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			s.logFn("Kill pid=%d signal=%d: process already gone", pid, req.Signal)
			return &emptypb.Empty{}, nil
		}
		s.logFn("Kill pid=%d signal=%d failed: %v", pid, req.Signal, err)
		return nil, fmt.Errorf("kill pid=%d signal=%d: %w", pid, req.Signal, err)
	}
	s.logFn("Kill pid=%d signal=%d", pid, req.Signal)
	return &emptypb.Empty{}, nil
}

// Delete removes the surviving cgroup dir and reports the recorded exit
// state so containerd can close the task. It does not wait for QEMU to
// exit: callers observe exit via Wait/watchExit. If QEMU has not exited
// yet, the first Delete records the terminal stamp under the lock and
// reports it; a retried Delete (containerd redelivery after a lost
// response) reports that same stamp instead of stamping a fresh one, so
// one task has one exit time however many times Delete lands. The
// recorded state matches the response: State/Wait after Delete see the
// stamp Delete handed out, and watchExit does not overwrite it.
func (s *adoptedTaskService) Delete(_ context.Context, _ *taskAPI.DeleteRequest) (*taskAPI.DeleteResponse, error) {
	s.mu.Lock()
	pid := s.qemuPid
	if !s.exited {
		s.exited = true
		s.exitedAt = s.clockOrReal()
	}
	exitedAt := s.exitedAt
	exitCode := s.exitCode
	// Delete is terminal: release any Wait blocked before it, or that
	// waiter hangs until its ctx ends (or the still-alive QEMU exits
	// and watchExit polls it) despite State already reporting STOPPED.
	// Swap the slice out under the lock (same hand-off as watchExit)
	// so a later watchExit finds no waiters and cannot double-close.
	waiters := s.waiters
	s.waiters = nil
	s.mu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
	// Try to clean up the surviving cgroup. Best-effort, but a leftover
	// directory is picked up by the next pid lookup, so record the failure.
	// removeAdoptedCgroup is itself re-run safe (missing dir is success),
	// so a duplicate Delete converging on the same cleanup is harmless.
	if pid > 0 {
		if err := removeAdoptedCgroup(pid); err != nil {
			s.logFn("Delete: removing adopted cgroup for pid=%d: %v", pid, err)
		}
	}
	s.logFn("Delete: pid=%d exited=true code=%d", pid, exitCode)
	return &taskAPI.DeleteResponse{
		Pid:        uint32(pid),
		ExitStatus: exitCode,
		ExitedAt:   timestamppb.New(exitedAt),
	}, nil
}

// Connect lets containerd query our pid (the shim's pid).
func (s *adoptedTaskService) Connect(_ context.Context, _ *taskAPI.ConnectRequest) (*taskAPI.ConnectResponse, error) {
	s.mu.Lock()
	taskPid := s.qemuPid
	s.mu.Unlock()
	return &taskAPI.ConnectResponse{
		ShimPid: uint32(os.Getpid()),
		TaskPid: uint32(taskPid),
	}, nil
}

// Shutdown stops the ttrpc server.
func (s *adoptedTaskService) Shutdown(_ context.Context, _ *taskAPI.ShutdownRequest) (*emptypb.Empty, error) {
	s.logFn("Shutdown received")
	// sync.Once guards the close so concurrent ttrpc-dispatched Shutdown
	// calls cannot both pass a non-atomic select/default check and double
	// close(shutdownCh), which panics. Mirrors the factory's quitOnce.
	s.shutdownOnce.Do(func() { close(s.shutdownCh) })
	return &emptypb.Empty{}, nil
}

// Pids reports the adopted QEMU pid (single-process task).
func (s *adoptedTaskService) Pids(_ context.Context, _ *taskAPI.PidsRequest) (*taskAPI.PidsResponse, error) {
	s.mu.Lock()
	pid := s.qemuPid
	s.mu.Unlock()
	if pid == 0 {
		return &taskAPI.PidsResponse{}, nil
	}
	return &taskAPI.PidsResponse{
		Processes: []*taskTypes.ProcessInfo{{Pid: uint32(pid)}},
	}, nil
}

// watchExit polls /proc/<pid> for QEMU exit and signals waiters.
// Polling beats pidfd here because the shim must work across kernel
// versions where pidfd_open isn't available without CGO.
func (s *adoptedTaskService) watchExit() {
	// A panic here would kill the shim, leaving containerd with a task it
	// can no longer Wait on or Kill.
	defer func() {
		if rec := recover(); rec != nil {
			s.logFn("watchExit panic: %v\n%s", rec, debug.Stack())
		}
	}()
	s.mu.Lock()
	pid := s.qemuPid
	s.mu.Unlock()
	for {
		// Shutdown closes shutdownCh: without this arm the poller leaks
		// one goroutine for the life of a still-running adopted QEMU
		// (Delete marks the task exited but does not kill QEMU), holding
		// the service alive after runServer has returned.
		select {
		case <-s.shutdownCh:
			return
		default:
		}
		if !pidAlive(pid) {
			s.mu.Lock()
			// First terminal record wins: if Delete already recorded
			// the exit (containerd closed the task before the poll
			// saw the process gone), keep its stamp and code instead
			// of rewriting history containerd already consumed.
			if !s.exited {
				s.exited = true
				s.exitedAt = s.clockOrReal()
				s.exitCode = 0 // we can't know the actual exit code of an adopted process
			}
			waiters := s.waiters
			s.waiters = nil
			s.mu.Unlock()
			s.logFn("watchExit: pid=%d gone, signaling %d waiter(s)", pid, len(waiters))
			for _, ch := range waiters {
				close(ch)
			}
			return
		}
		select {
		case <-s.shutdownCh:
			return
		case <-time.After(watchExitPollInterval):
		}
	}
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	// /proc/<pid> exists for zombies too. An adopted QEMU whose parent
	// never waits leaves a zombie entry indefinitely, so Stat alone
	// would pin watchExit polling forever and never signal Wait.
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	// Field 2 (comm) is parenthesized and may contain spaces/parens, so
	// the state is the first field after the last ')': R/S/D/T/t/Z/X/x.
	s := string(data)
	i := strings.LastIndexByte(s, ')')
	// A stat with no parseable state (truncated read, format change)
	// must not read as alive: watchExit polls this in an unbounded
	// loop, so an alive verdict here would pin Wait forever. The
	// process is gone for our purposes when we cannot prove it runs.
	if i < 0 || i+2 >= len(s) {
		return false
	}
	switch s[i+2] {
	case 'Z', 'X', 'x':
		return false
	}
	return true
}

// lookupAdoptedQEMUPid reads the cgroup.procs file for the named
// sandbox, finds the QEMU pid (qemu-system-* in /proc/<pid>/comm),
// and returns it. Multiple pids in the cgroup is normal (qemu +
// kvm-nx-lpage-recovery-N kernel thread); we want the userspace one.
func lookupAdoptedQEMUPid(sandboxID string) (int, error) {
	procsPath := filepath.Join(adoptedCgroupRoot, sandboxID, "cgroup.procs")
	data, err := os.ReadFile(procsPath)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", procsPath, err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		pidStr := strings.TrimSpace(line)
		if pidStr == "" {
			continue
		}
		pid, err := strconv.Atoi(pidStr)
		if err != nil {
			continue
		}
		comm, err := os.ReadFile(filepath.Join("/proc", pidStr, "comm"))
		if err != nil {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(string(comm)), "qemu-system") {
			return pid, nil
		}
	}
	return 0, fmt.Errorf("no qemu-system process in %s", procsPath)
}

// removeAdoptedCgroup attempts to rmdir the surviving cgroup tree
// after QEMU is gone. cgroup v2 requires the directory to be empty.
// A leftover directory is scanned by the next lookupAdoptedQEMUPid, so
// removals that fail are reported rather than dropped.
func removeAdoptedCgroup(qemuPid int) error {
	// Walk adoptedCgroupRoot looking for a cgroup containing the pid.
	entries, err := os.ReadDir(adoptedCgroupRoot)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(adoptedCgroupRoot, e.Name())
		procs, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		if err != nil {
			continue
		}
		otherAlive := false
		for _, line := range strings.Split(string(procs), "\n") {
			pid, err := strconv.Atoi(strings.TrimSpace(line))
			if err != nil || pid == qemuPid {
				continue
			}
			otherAlive = true
			break
		}
		if otherAlive {
			continue
		}
		if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("removing stale cgroup %s: %w", dir, err))
		}
	}
	return errors.Join(errs...)
}

// Unimplemented TTRPCTaskService methods, present so the type
// satisfies the interface; an adopted task does not need
// containerd-side checkpoint, exec, pty resize, IO redirection, or
// resource updates. Pause/Resume could later trigger QMP stop/cont
// but stock containerd doesn't issue them for kata-style tasks.

func (s *adoptedTaskService) Pause(_ context.Context, _ *taskAPI.PauseRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (s *adoptedTaskService) Resume(_ context.Context, _ *taskAPI.ResumeRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (s *adoptedTaskService) Checkpoint(_ context.Context, _ *taskAPI.CheckpointTaskRequest) (*emptypb.Empty, error) {
	return nil, errors.New("checkpoint not supported on adopted tasks")
}
func (s *adoptedTaskService) Exec(_ context.Context, _ *taskAPI.ExecProcessRequest) (*emptypb.Empty, error) {
	return nil, errors.New("exec not supported on adopted tasks (use kata-runtime exec via vsock)")
}
func (s *adoptedTaskService) ResizePty(_ context.Context, _ *taskAPI.ResizePtyRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (s *adoptedTaskService) CloseIO(_ context.Context, _ *taskAPI.CloseIORequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (s *adoptedTaskService) Update(_ context.Context, _ *taskAPI.UpdateTaskRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (s *adoptedTaskService) Stats(_ context.Context, _ *taskAPI.StatsRequest) (*taskAPI.StatsResponse, error) {
	return &taskAPI.StatsResponse{}, nil
}

// v2Adapter wraps adoptedTaskService to implement the v2 task API
// for containerd 2.2.x clients that haven't migrated to v3 yet.
type v2Adapter struct {
	inner *adoptedTaskService
}

// proxyCall translates a v2 request into v3req, runs call, and translates
// the response back. Both generations are generated from the same proto
// shape, so the bytes round-trip.
func proxyCall[ReqV2 proto.Message, RespV2 proto.Message, ReqV3 proto.Message, RespV3 proto.Message](
	ctx context.Context,
	req ReqV2,
	v3req ReqV3,
	call func(context.Context, ReqV3) (RespV3, error),
	newResp func() RespV2,
) (RespV2, error) {
	if err := proxyMessage(req, v3req); err != nil {
		var zero RespV2
		return zero, err
	}
	v3resp, err := call(ctx, v3req)
	if err != nil {
		var zero RespV2
		return zero, err
	}
	out := newResp()
	return out, proxyMessage(v3resp, out)
}

func proxyMessage(in proto.Message, out proto.Message) error {
	if in == nil {
		return nil
	}
	data, err := proto.Marshal(in)
	if err != nil {
		return err
	}
	return proto.Unmarshal(data, out)
}

func (a *v2Adapter) State(ctx context.Context, req *taskAPIv2.StateRequest) (*taskAPIv2.StateResponse, error) {
	return proxyCall(ctx, req, &taskAPI.StateRequest{}, a.inner.State, func() *taskAPIv2.StateResponse { return &taskAPIv2.StateResponse{} })
}

func (a *v2Adapter) Create(ctx context.Context, req *taskAPIv2.CreateTaskRequest) (*taskAPIv2.CreateTaskResponse, error) {
	return proxyCall(ctx, req, &taskAPI.CreateTaskRequest{}, a.inner.Create, func() *taskAPIv2.CreateTaskResponse { return &taskAPIv2.CreateTaskResponse{} })
}

func (a *v2Adapter) Start(ctx context.Context, req *taskAPIv2.StartRequest) (*taskAPIv2.StartResponse, error) {
	return proxyCall(ctx, req, &taskAPI.StartRequest{}, a.inner.Start, func() *taskAPIv2.StartResponse { return &taskAPIv2.StartResponse{} })
}

func (a *v2Adapter) Delete(ctx context.Context, req *taskAPIv2.DeleteRequest) (*taskAPIv2.DeleteResponse, error) {
	return proxyCall(ctx, req, &taskAPI.DeleteRequest{}, a.inner.Delete, func() *taskAPIv2.DeleteResponse { return &taskAPIv2.DeleteResponse{} })
}

func (a *v2Adapter) Pids(ctx context.Context, req *taskAPIv2.PidsRequest) (*taskAPIv2.PidsResponse, error) {
	return proxyCall(ctx, req, &taskAPI.PidsRequest{}, a.inner.Pids, func() *taskAPIv2.PidsResponse { return &taskAPIv2.PidsResponse{} })
}

func proxyEmpty[ReqV2 proto.Message, ReqV3 proto.Message](ctx context.Context, req ReqV2, v3req ReqV3, call func(context.Context, ReqV3) (*emptypb.Empty, error)) (*emptypb.Empty, error) {
	if err := proxyMessage(req, v3req); err != nil {
		return nil, err
	}
	return call(ctx, v3req)
}

func (a *v2Adapter) Pause(ctx context.Context, req *taskAPIv2.PauseRequest) (*emptypb.Empty, error) {
	return proxyEmpty(ctx, req, &taskAPI.PauseRequest{}, a.inner.Pause)
}
func (a *v2Adapter) Resume(ctx context.Context, req *taskAPIv2.ResumeRequest) (*emptypb.Empty, error) {
	return proxyEmpty(ctx, req, &taskAPI.ResumeRequest{}, a.inner.Resume)
}
func (a *v2Adapter) Checkpoint(ctx context.Context, req *taskAPIv2.CheckpointTaskRequest) (*emptypb.Empty, error) {
	return proxyEmpty(ctx, req, &taskAPI.CheckpointTaskRequest{}, a.inner.Checkpoint)
}
func (a *v2Adapter) Kill(ctx context.Context, req *taskAPIv2.KillRequest) (*emptypb.Empty, error) {
	return proxyEmpty(ctx, req, &taskAPI.KillRequest{}, a.inner.Kill)
}
func (a *v2Adapter) Exec(ctx context.Context, req *taskAPIv2.ExecProcessRequest) (*emptypb.Empty, error) {
	return proxyEmpty(ctx, req, &taskAPI.ExecProcessRequest{}, a.inner.Exec)
}
func (a *v2Adapter) ResizePty(ctx context.Context, req *taskAPIv2.ResizePtyRequest) (*emptypb.Empty, error) {
	return proxyEmpty(ctx, req, &taskAPI.ResizePtyRequest{}, a.inner.ResizePty)
}
func (a *v2Adapter) CloseIO(ctx context.Context, req *taskAPIv2.CloseIORequest) (*emptypb.Empty, error) {
	return proxyEmpty(ctx, req, &taskAPI.CloseIORequest{}, a.inner.CloseIO)
}
func (a *v2Adapter) Update(ctx context.Context, req *taskAPIv2.UpdateTaskRequest) (*emptypb.Empty, error) {
	return proxyEmpty(ctx, req, &taskAPI.UpdateTaskRequest{}, a.inner.Update)
}
func (a *v2Adapter) Wait(ctx context.Context, req *taskAPIv2.WaitRequest) (*taskAPIv2.WaitResponse, error) {
	return proxyCall(ctx, req, &taskAPI.WaitRequest{}, a.inner.Wait, func() *taskAPIv2.WaitResponse { return &taskAPIv2.WaitResponse{} })
}
func (a *v2Adapter) Stats(ctx context.Context, req *taskAPIv2.StatsRequest) (*taskAPIv2.StatsResponse, error) {
	return proxyCall(ctx, req, &taskAPI.StatsRequest{}, a.inner.Stats, func() *taskAPIv2.StatsResponse { return &taskAPIv2.StatsResponse{} })
}
func (a *v2Adapter) Connect(ctx context.Context, req *taskAPIv2.ConnectRequest) (*taskAPIv2.ConnectResponse, error) {
	return proxyCall(ctx, req, &taskAPI.ConnectRequest{}, a.inner.Connect, func() *taskAPIv2.ConnectResponse { return &taskAPIv2.ConnectResponse{} })
}
func (a *v2Adapter) Shutdown(ctx context.Context, req *taskAPIv2.ShutdownRequest) (*emptypb.Empty, error) {
	return proxyEmpty(ctx, req, &taskAPI.ShutdownRequest{}, a.inner.Shutdown)
}

// maxBundleConfigBytes caps the pod-controlled bundle config.json read.
// A real OCI spec is tens of KB; decodeAdoptedSandboxID only needs the
// annotations map, so an unbounded read buys nothing.
const maxBundleConfigBytes = 1 << 20

// readAdoptedSandboxID extracts the
// `katamaran.io/adopted-sandbox-id` annotation from the OCI bundle
// dir's config.json. An absent annotation returns "" with a nil error so
// the caller can fall back to the default sandbox id; a config.json that
// cannot be read is an error, because falling back would resolve some other
// migration's QEMU.
func readAdoptedSandboxID(bundleDir string) (string, error) {
	if bundleDir == "" {
		return "", nil
	}
	path := filepath.Join(bundleDir, "config.json")
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("reading OCI bundle config: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBundleConfigBytes+1))
	if err != nil {
		return "", fmt.Errorf("reading OCI bundle config: %w", err)
	}
	if len(data) > maxBundleConfigBytes {
		return "", fmt.Errorf("reading OCI bundle config: %s exceeds %d bytes", path, maxBundleConfigBytes)
	}
	return decodeAdoptedSandboxID(data)
}

// decodeAdoptedSandboxID reads the adopted-sandbox-id annotation out of an
// OCI bundle config.json. config.json is pod-controlled input: anyone who can
// create a pod with runtimeClassName=katamaran-adopted writes it, and the
// value is later joined into a cgroup path. Decode only the annotations map:
// the full OCI runtime spec is large and a shim has no business modeling it,
// but the value still has to come from a real JSON string. A substring scan
// for `"<annotation>":"` also matches the needle inside another annotation's
// or label's value, and the shim would then adopt a sandbox nobody asked for.
func decodeAdoptedSandboxID(data []byte) (string, error) {
	var spec struct {
		Annotations map[string]string `json:"annotations"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return "", fmt.Errorf("decoding OCI bundle config: %w", err)
	}
	value, ok := spec.Annotations[adoptedSandboxAnnotation]
	if !ok {
		return "", nil
	}
	return value, nil
}

// validatedShimSocketPath checks the socket path runStart handed to
// the server child via KATAMARAN_SHIM_SOCKET_PATH. Empty is accepted
// for backward compatibility (a child started by an older parent that
// did not set it; removeShimSocket then no-ops). A non-empty path must
// name the socket runStart bound: an absolute path directly under
// shimSocketDir, no traversal, no control characters. Rejecting here
// keeps a forged or mis-set env var from turning the deferred
// removeShimSocket into an unlink of an arbitrary node file.
func validatedShimSocketPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("KATAMARAN_SHIM_SOCKET_PATH %q contains control characters", p)
		}
	}
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) || filepath.Dir(clean) != filepath.Clean(shimSocketDir) {
		return "", fmt.Errorf("KATAMARAN_SHIM_SOCKET_PATH %q is not a socket path under %s", p, shimSocketDir)
	}
	return clean, nil
}
