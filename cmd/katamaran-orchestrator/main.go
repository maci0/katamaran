// katamaran-orchestrator is a thin CLI wrapper around the orchestrator
// package. It reads a single JSON-encoded orchestrator.Request from stdin,
// submits the migration, and streams structured StatusUpdate events as
// newline-delimited JSON on stdout. Exit codes: 0 on PhaseSucceeded, 1 on
// PhaseFailed or runtime error, 2 on argument/decoding errors, 130 on
// signal-induced shutdown.
//
// Intended for scripts and CI pipelines that want a structured (not
// bash-tail) migration runner. The dashboard and the Migration CRD
// reconciler call into the orchestrator package directly rather than
// shelling out to this binary.
//
// Run with --help for a request example.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/clispec"
	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/orchestrator"
)

const (
	// stopAfterSignalTimeout bounds the post-signal Orchestrator.Stop call.
	// Two Job deletes against the apiserver normally finish in well under a
	// second; the budget matches the controller's deletion path so a stalled
	// apiserver cannot pin this goroutine forever.
	stopAfterSignalTimeout = 30 * time.Second

	// signalExitGrace is how long main waits after a signal for the watch
	// stream to close before exiting 130 anyway. The normal path closes the
	// stream as soon as Stop cancels the orchestrator's poll loop; if Stop's
	// deletes stall past their budget the poll loop keeps running and the
	// channel would never close, hanging the CLI despite the interrupt.
	signalExitGrace = 10 * time.Second
)

func printUsage(w io.Writer) {
	fmt.Fprintf(w, `katamaran-orchestrator: Submit a Migration request (JSON on stdin) and stream NDJSON status updates

Usage:
  echo '<json>' | katamaran-orchestrator [flags]
  katamaran-orchestrator schema [command]
  katamaran-orchestrator version
  katamaran-orchestrator --version
  katamaran-orchestrator --help

I/O:
  stdin    A single JSON-encoded orchestrator.Request object (required; max 1 MiB).
  stdout   Newline-delimited JSON status updates (one object per line) until a
           terminal phase is reached. Fields: id, phase, time, msg, err,
           ram_transferred, ram_total, downtime_ms, applied_downtime_ms,
           rtt_ms, auto_downtime.
  stderr   Diagnostic messages and errors.

Flags:
  --kubeconfig string    Optional path to kubeconfig (out-of-cluster only)
  --log-format string    Log output format: 'text' or 'json' (default "text")
  --log-level string     Log level: 'debug', 'info', 'warn'/'warning', or 'error' (default "info")

Other:
  -o, --output FMT       Output format: auto, text, or json [default: auto]; also -oFMT and --output=FMT. auto stays text on a pipe
  -v, --version          Show version and exit
  -h, --help             Show this help and exit

Exit codes:
  0   PhaseSucceeded
  1   PhaseFailed or runtime error
  2   Argument or request-decoding error
  130 Interrupted by signal (SIGINT/SIGTERM)

Example:
  echo '{
    "SourceNode":"worker-a","DestNode":"worker-b","DestIP":"10.0.0.20",
    "Image":"localhost/katamaran:dev",
    "SourcePod":{"Namespace":"default","Name":"kata-demo"},
    "DestPod":{"Namespace":"default","Name":"kata-dest-shell"},
    "SharedStorage":true,"ReplayCmdline":true
  }' | katamaran-orchestrator
`)
}

// isStdinTTY reports whether stdin is connected to a terminal. The CLI is
// designed to take a piped JSON request; if a user runs the binary
// interactively without piping, ReadAll would block forever waiting for
// EOF, so this lets us fail fast with a helpful message instead.
//
// The check asks the kernel for a terminal, not merely for a character
// device: /dev/null and /dev/zero are character devices too, and a
// "stdin is a terminal" message for `< /dev/null` would send a script
// author looking for a TTY that was never there.
func isStdinTTY(f *os.File) bool {
	return term.IsTerminal(int(f.Fd()))
}

func specDoc() clispec.Doc {
	return clispec.New("katamaran-orchestrator", buildinfo.Version, "Submit a migration request and stream status updates.", []clispec.Command{{
		Name:         "run",
		Bare:         true,
		Description:  "Read one migration request from stdin and write status lines on stdout. Invoked as katamaran-orchestrator with no subcommand; the word run is accepted as a no-op prefix. A retry is not safe.",
		Effects:      "non_idempotent",
		OutputKind:   "stream",
		StreamFormat: "ndjson",
	}}, clispec.ErrorsWithSignal())
}

// gateDoc is specDoc plus the value-flag names derived from a FlagSet
// mirroring the flags the binary parses, so Gate's --output scan never
// mistakes a flag value for the output flag.
func gateDoc() clispec.Doc {
	fs := flag.NewFlagSet("katamaran-orchestrator", flag.ContinueOnError)
	fs.String("kubeconfig", "", "")
	fs.String("log-format", "", "")
	fs.String("log-level", "", "")
	var common buildinfo.CommonFlags
	common.Register(fs)
	doc := specDoc()
	doc.ValueFlags = clispec.ValueFlags(fs)
	return doc
}

var cliOutputMode = "auto"

func exitCLI(code int) {
	clispec.Finish(os.Stderr, cliOutputMode, code)
	os.Exit(code)
}

func main() {
	mode, args, code, handled := clispec.Gate(os.Args[1:], os.Stdout, os.Stderr, "katamaran-orchestrator", buildinfo.Version, gateDoc(), printUsage)
	cliOutputMode = mode
	if handled {
		exitCLI(code)
	}
	fs := flag.NewFlagSet("katamaran-orchestrator", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	kubeconfig := fs.String("kubeconfig", "", "Optional path to kubeconfig (out-of-cluster only)")
	logFormat := fs.String("log-format", "text", "Log output format: 'text' or 'json'")
	logLevel := fs.String("log-level", "info", "Log level: 'debug', 'info', 'warn'/'warning', or 'error'")
	var common buildinfo.CommonFlags
	common.Register(fs)
	fs.Usage = func() { printUsage(os.Stderr) }
	if err := fs.Parse(args); err != nil {
		exitCLI(2)
	}
	common.Format = mode
	if code, handled := common.Act(fs, "katamaran-orchestrator", os.Stdout, os.Stderr, printUsage); handled {
		exitCLI(code)
	}

	*logFormat = logging.AsciiLower(*logFormat)
	*logLevel = logging.AsciiLower(*logLevel)
	if err := logging.SetupLogger(os.Stderr, *logFormat, *logLevel, "katamaran-orchestrator"); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n\n", err)
		printUsage(os.Stderr)
		exitCLI(2)
	}

	if isStdinTTY(os.Stdin) {
		fmt.Fprintf(os.Stderr, "Error: stdin is a terminal; pipe a JSON request, e.g. `echo '{...}' | katamaran-orchestrator`\n\n")
		printUsage(os.Stderr)
		exitCLI(2)
	}
	req, err := readRequest(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n\n", err)
		printUsage(os.Stderr)
		exitCLI(2)
	}
	if err := orchestrator.Validate(req); err != nil {
		fmt.Fprintf(os.Stderr, "Error: invalid request: %v\n\n", err)
		printUsage(os.Stderr)
		exitCLI(2)
	}

	// Catch SIGINT/SIGTERM so a Ctrl-C cleanly stops the in-flight migration.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	o, err := orchestrator.New(*kubeconfig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: orchestrator init: %v\n", err)
		exitCLI(1)
	}
	id, err := o.Apply(ctx, req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: apply: %v\n", err)
		exitCLI(1)
	}
	updates, err := o.Watch(ctx, id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: watch: %v\n", err)
		exitCLI(1)
	}

	enc := json.NewEncoder(os.Stdout)
	go func() {
		<-ctx.Done()
		// Best-effort stop on signal. The watcher will still emit the final
		// PhaseFailed update once the orchestrator finishes tearing down.
		// A failed Stop leaves the source/dest Jobs running to their natural
		// end while the CLI reports 130, so surface it instead of discarding.
		// Bounded like every other Orchestrator.Stop caller (dashboard,
		// controller): run cancellation happens inside Stop after the Job
		// deletes, so without a deadline a stalled apiserver would keep this
		// goroutine, and with it the poll loop, alive forever.
		stopCtx, cancel := context.WithTimeout(context.Background(), stopAfterSignalTimeout)
		defer cancel()
		if err := o.Stop(stopCtx, id); err != nil && !errors.Is(err, orchestrator.ErrUnknownID) {
			slog.Warn("Orchestrator stop after signal failed; migration Jobs may continue until terminal state",
				"migration_id", string(id), "error", err)
		}
	}()
	// Watchdog: guarantee the 130 exit even when the stream never closes.
	// If Stop's Job deletes stall, poll keeps running and updates stays open;
	// without this the CLI would hang after Ctrl-C with no signal to the user.
	drained := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-drained:
			return // clean completion; nothing to guard
		}
		timer := time.NewTimer(signalExitGrace)
		defer timer.Stop()
		select {
		case <-drained:
		case <-timer.C:
			slog.Warn("Status stream did not close after signal; exiting and leaving migration Jobs to their natural end",
				"migration_id", string(id), "grace_ms", logging.DurationMS(signalExitGrace))
			exitCLI(130)
		}
	}()
	exit := 0
	var lastPhase orchestrator.StatusPhase
	for u := range updates {
		if err := enc.Encode(newStatusOutput(u)); err != nil {
			fmt.Fprintf(os.Stderr, "Error: write status update: %v\n", err)
			exitCLI(1)
		}
		lastPhase = u.Phase
		if u.Phase == orchestrator.PhaseFailed {
			exit = 1
		}
	}
	close(drained)
	// A stream that closes without a terminal phase means the migration's
	// outcome is unknown (e.g. the orchestrator's poll loop died). The
	// controller treats that exact condition as failed
	// (katamaran_migrations_watch_lost_total); a script or CI job consuming
	// this CLI must not see exit 0 for it.
	if lastPhase != orchestrator.PhaseSucceeded && lastPhase != orchestrator.PhaseFailed {
		fmt.Fprintf(os.Stderr, "Error: status stream closed before reaching a terminal phase (last phase %q); migration outcome unknown\n", lastPhase)
		exit = 1
	}
	// Signal-induced shutdown surfaces 130 even when the orchestrator
	// emitted a final PhaseFailed update during teardown: otherwise a
	// Ctrl-C looks indistinguishable from a real migration failure.
	if ctx.Err() != nil {
		exitCLI(130)
	}
	exitCLI(exit)
}
