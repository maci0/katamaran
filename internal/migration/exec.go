package migration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"

	"unicode/utf8"

	"github.com/maci0/katamaran/internal/logging"
)

const maxCommandOutputBytes = 64 * 1024

type cappedCommandOutput struct {
	// os/exec may call Write concurrently when Stdout and Stderr point at
	// the same writer (runCmd does exactly that): each stream gets its own
	// copying goroutine in os/exec. strings.Builder is not safe for
	// concurrent use and Write/String must be serialised or the interleaved
	// appends corrupt the buffer and race the truncated flag.
	mu        sync.Mutex
	b         strings.Builder
	truncated bool
}

func (o *cappedCommandOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.truncated {
		return len(p), nil
	}
	if remaining := maxCommandOutputBytes - o.b.Len(); remaining > 0 {
		if len(p) > remaining {
			// Keep only the grapheme-safe prefix of what fits: a byte
			// cap landing after "e", a ZWJ, or one regional indicator
			// would otherwise keep an orphan that renders as
			// different text. TruncateUTF8PrefixBytes needs the byte
			// after the cap to decide, which only this call sees.
			joined := make([]byte, 0, o.b.Len()+len(p))
			joined = append(joined, o.b.String()...)
			joined = append(joined, p...)
			keep := logging.TruncateUTF8PrefixBytes(joined, maxCommandOutputBytes)
			o.b.Reset()
			_, _ = o.b.Write(joined[:keep])
			o.truncated = true
		} else {
			_, _ = o.b.Write(p)
		}
	} else {
		o.truncated = true
	}
	return len(p), nil
}

func (o *cappedCommandOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	// Command output is arbitrary bytes, not necessarily UTF-8. Trim the
	// partial rune at the byte cap first (sanitizing first would turn it
	// into a spurious U+FFFD), then replace any remaining invalid bytes
	// so error strings, JSON encoders, and log scrapers see valid UTF-8.
	s := o.b.String()
	if o.truncated {
		start := len(s) - 1
		for start > 0 && len(s)-start < utf8.UTFMax && !utf8.RuneStart(s[start]) {
			start--
		}
		if start >= 0 && !utf8.FullRuneInString(s[start:]) {
			s = s[:start]
		}
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		s += "... [truncated]"
	}
	return logging.SanitizeUTF8(s)
}

// runCmdInNetns executes a command inside the given network namespace.
// If netnsPath is empty, it runs the command in the current namespace.
func runCmdInNetns(ctx context.Context, netnsPath string, name string, args ...string) error {
	if netnsPath == "" {
		return runCmd(ctx, name, args...)
	}
	nsArgs := append([]string{"--net=" + netnsPath, name}, args...)
	return runCmd(ctx, "nsenter", nsArgs...)
}

// runCmd executes an external command. It captures combined stdout/stderr and
// returns a wrapped error including the full command line and output on failure.
// If the context was cancelled or expired, the returned error wraps ctx.Err()
// (context.Canceled or context.DeadlineExceeded) for caller detection.
//
// A caller context with no deadline gets a bounded one (cleanupTimeout,
// the repo's existing 10s knob): every runCmd call site runs a local
// ip/tc/nsenter subcommand that completes in milliseconds, and an
// unbounded context would hang the migration until the Job deadline with
// no error. A caller deadline sooner than that wins unchanged.
func runCmd(ctx context.Context, name string, args ...string) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cleanupTimeout)
		defer cancel()
	}
	slog.Debug("Executing command", "command", name, "args", args)
	start := migrationNow()
	cmd := exec.CommandContext(ctx, name, args...)
	var out cappedCommandOutput
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("command cancelled: %s %v: %w", name, args, ctx.Err())
		}
		errMsg := strings.TrimSpace(out.String())
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if errMsg != "" {
				return fmt.Errorf("executing %s %v (exit %d): %s: %w", name, args, exitErr.ExitCode(), errMsg, err)
			}
			return fmt.Errorf("executing %s %v (exit %d): %w", name, args, exitErr.ExitCode(), err)
		}
		if errMsg != "" {
			return fmt.Errorf("executing %s %v: %s: %w", name, args, errMsg, err)
		}
		return fmt.Errorf("executing %s %v: %w", name, args, err)
	}
	slog.Debug("Command completed", "command", name, "duration_ms", logging.DurationMS(migrationNow().Sub(start)))
	return nil
}
