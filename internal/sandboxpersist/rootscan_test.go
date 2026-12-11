package sandboxpersist

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFindSandboxPersist_NonDirRootLogsWarning pins the error-path slice:
// a root that exists but cannot be scanned (a regular file, so ReadDir
// fails with ENOTDIR rather than ENOENT) must return nil and leave a
// warning naming the root, instead of the same silent nil as the
// not-yet-created root the factory poller treats as routine.
func TestFindSandboxPersist_NonDirRootLogsWarning(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))

	fileRoot := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileRoot, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file root: %v", err)
	}
	if got := FindSandboxPersist(fileRoot); got != nil {
		t.Fatalf("FindSandboxPersist = %+v, want nil for a non-directory root", got)
	}
	out := logs.String()
	if !strings.Contains(out, "Failed to scan Kata sandbox root") || !strings.Contains(out, fileRoot) {
		t.Fatalf("expected a warning naming the root %q, got %s", fileRoot, out)
	}
}

// TestFindSandboxPersist_MissingRootStaysQuiet pins the other half: a
// missing root is the normal pre-Kata state and must not warn on every
// poll, only return nil.
func TestFindSandboxPersist_MissingRootStaysQuiet(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))

	if got := FindSandboxPersist(filepath.Join(t.TempDir(), "no-such-root")); got != nil {
		t.Fatalf("FindSandboxPersist = %+v, want nil for missing root", got)
	}
	if logs.Len() != 0 {
		t.Fatalf("missing root logged %q, want silence", logs.String())
	}
}
