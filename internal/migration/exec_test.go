package migration

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCappedCommandOutputUTF8(t *testing.T) {
	t.Parallel()
	for _, char := range []string{"é", "磁", "\U0001f600"} {
		for kept := 0; kept <= len(char); kept++ {
			prefix := strings.Repeat("x", maxCommandOutputBytes-kept)
			input := prefix + char + "tail"
			want := prefix
			if kept == len(char) {
				want += char
			}
			want += "\n... [truncated]"
			for split := len(prefix); split <= len(prefix)+len(char); split++ {
				var out cappedCommandOutput
				for _, chunk := range []string{input[:split], input[split:]} {
					if n, err := out.Write([]byte(chunk)); n != len(chunk) || err != nil {
						t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(chunk))
					}
				}
				if got := out.String(); got != want {
					t.Fatalf("char %q, kept %d, split %d: output differs at byte limit", char, kept, split)
				}
			}
		}
	}
	// Untruncated output is preserved verbatim, except invalid UTF-8
	// which is replaced with U+FFFD (see TestSanitizeInvalidUTF8): raw
	// bytes must not reach log/JSON consumers, but valid text (including
	// the NFD sequence cafe+combining acute) is untouched.
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"cafe\u0301", "cafe\u0301"},
		{"\xff", "�"},
		{strings.Repeat("x", maxCommandOutputBytes-2) + "é", strings.Repeat("x", maxCommandOutputBytes-2) + "é"},
	} {
		var out cappedCommandOutput
		for i := range len(tc.in) {
			_, _ = out.Write([]byte(tc.in[i : i+1]))
		}
		if got := out.String(); got != tc.want {
			t.Fatal("untruncated output changed")
		}
	}
}

// A byte cap landing inside a grapheme cluster (after "e" before its
// combining mark, after a ZWJ, between regional indicators, before an
// emoji modifier) must drop the whole cluster, not keep the orphaned
// half that renders as different text.
func TestCappedCommandOutputGraphemeBoundary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		tail string
		cut  int
		bad  string
	}{
		{"combining", "e\u0301", 1, "e\n... [truncated]"},
		{"zwj-after", "\U0001f468\u200d\U0001f469", 7, "‍\n... [truncated]"},
		{"flag-half", "\U0001f1fa\U0001f1f8", 4, "\U0001f1fa\n... [truncated]"},
		{"skin-mod", "\U0001f44b\U0001f3fd", 4, "\U0001f44b\n... [truncated]"},
	}
	for _, tc := range cases {
		prefix := strings.Repeat("x", maxCommandOutputBytes-tc.cut)
		input := prefix + tc.tail + "more-data-beyond-cap"
		var out cappedCommandOutput
		_, _ = out.Write([]byte(input))
		if got := out.String(); strings.Contains(got, tc.bad) {
			t.Errorf("%s: grapheme orphan survived truncation: suffix %q", tc.name, got[len(got)-40:])
		}
	}
}

func TestRunCmd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires linux")
	}
	t.Parallel()

	ctx := context.Background()

	tests := []struct {
		name    string
		cmd     string
		args    []string
		wantErr string
	}{
		{"Success", "true", nil, ""},
		{"Failure", "false", nil, "executing false"},
		{"WithOutput", "sh", []string{"-c", "echo 'failure output' >&2; exit 1"}, "failure output"},
		{"NotFound", "nonexistent-binary-xyz-123", nil, "executing nonexistent"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := runCmd(ctx, tt.cmd, tt.args...)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected success, got: %v", err)
				}
			} else {
				if err == nil {
					t.Fatalf("expected error containing %q", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
				}
			}
		})
	}

	// Context cancellation tested separately so the 200ms timeout starts
	// counting from when the parallel subtest actually runs, not from
	// when it's registered.
	t.Run("ContextCancelled", func(t *testing.T) {
		t.Parallel()
		cancelCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		err := runCmd(cancelCtx, "sleep", "30")
		if err == nil {
			t.Fatal("expected error for cancelled context")
		}
		if !strings.Contains(err.Error(), "cancel") {
			t.Fatalf("expected error containing %q, got: %v", "cancel", err)
		}
	})
}

func TestRunCmdInNetns_EmptyNetns(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires linux")
	}
	t.Parallel()
	// With empty netnsPath, should delegate directly to runCmd.
	if err := runCmdInNetns(context.Background(), "", "true"); err != nil {
		t.Fatalf("expected success with empty netns, got: %v", err)
	}
}

func TestRunCmdInNetns_WithNetns(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires linux")
	}
	t.Parallel()
	// Use a nonexistent PID so nsenter always fails, even as root.
	// This ensures the test detects regressions where runCmdInNetns
	// silently skips the nsenter code path.
	err := runCmdInNetns(context.Background(), "/proc/999999999/ns/net", "true")
	if err == nil {
		t.Fatal("expected error for nonexistent netns")
	}
	if !strings.Contains(err.Error(), "nsenter") {
		t.Fatalf("expected nsenter-related error, got: %v", err)
	}
}

// TestCappedCommandOutputConcurrentStdoutStderr pins the os/exec contract
// runCmd relies on: Stdout and Stderr pointing at one writer means two
// copying goroutines call Write concurrently. Without serialisation the
// strings.Builder appends race and the truncated flag is torn, corrupting
// the captured output (and tripping -race).
func TestCappedCommandOutputConcurrentStdoutStderr(t *testing.T) {
	t.Parallel()
	var out cappedCommandOutput
	const writers = 4
	const perLoop = 100
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perLoop {
				_, _ = out.Write([]byte(fmt.Sprintf("w%d-%d\n", w, i)))
			}
		}()
	}
	wg.Wait()
	got := out.String()
	for w := range writers {
		if want := fmt.Sprintf("w%d-0\n", w); !strings.Contains(got, want) {
			t.Fatalf("output missing %q (concurrent Write corrupted buffer): %q", want, got[:200])
		}
	}
}
