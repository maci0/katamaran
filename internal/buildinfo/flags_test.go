package buildinfo

import (
	"bytes"
	"flag"
	"io"
	"strings"
	"testing"
)

// TestCommonFlagsAct pins the shared --help/--version/unexpected-argument
// handling every binary that delegates to Act. A regression here (help
// printing to stderr, --version exiting 2, stray args running the binary)
// would ship identically in every command that delegates to Act, so the contract is asserted
// once, at the source, rather than per binary.
func TestCommonFlagsAct(t *testing.T) {
	t.Parallel()

	act := func(t *testing.T, args []string, format string) (int, bool, string, string) {
		t.Helper()
		c := &CommonFlags{Format: format}
		fs := flag.NewFlagSet("testprog", flag.ContinueOnError)
		c.Register(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatalf("parse %v: %v", args, err)
		}
		var stdout, stderr bytes.Buffer
		code, handled := c.Act(fs, "testprog", &stdout, &stderr, func(w io.Writer) {
			_, _ = w.Write([]byte("USAGE\n"))
		})
		return code, handled, stdout.String(), stderr.String()
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"help long", []string{"--help"}},
		{"help short", []string{"-h"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, handled, stdout, stderr := act(t, tc.args, "auto")
			if !handled || code != 0 {
				t.Fatalf("code=%d handled=%v, want 0/true", code, handled)
			}
			if stdout != "USAGE\n" || stderr != "" {
				t.Fatalf("stdout=%q stderr=%q, want usage on stdout only", stdout, stderr)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		args   []string
		format string
		want   string
	}{
		{"version long text", []string{"--version"}, "auto", "testprog " + Version + "\n"},
		{"version short text", []string{"-v"}, "text", "testprog " + Version + "\n"},
		{"version json", []string{"--version"}, "json", "{\"version\":" + `"` + Version + `"}` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, handled, stdout, stderr := act(t, tc.args, tc.format)
			if !handled || code != 0 {
				t.Fatalf("code=%d handled=%v, want 0/true", code, handled)
			}
			if stdout != tc.want {
				t.Fatalf("stdout=%q, want %q", stdout, tc.want)
			}
			if stderr != "" {
				t.Fatalf("stderr=%q, want empty", stderr)
			}
		})
	}

	t.Run("help wins over version", func(t *testing.T) {
		t.Parallel()
		code, handled, stdout, _ := act(t, []string{"--help", "--version"}, "json")
		if !handled || code != 0 || stdout != "USAGE\n" {
			t.Fatalf("code=%d handled=%v stdout=%q, want help output", code, handled, stdout)
		}
	})

	t.Run("unexpected arguments", func(t *testing.T) {
		t.Parallel()
		code, handled, stdout, stderr := act(t, []string{"run", "extra"}, "auto")
		if !handled || code != 2 {
			t.Fatalf("code=%d handled=%v, want 2/true", code, handled)
		}
		if stdout != "" {
			t.Fatalf("stdout=%q, want empty", stdout)
		}
		if !strings.HasPrefix(stderr, "Error: unexpected arguments: run extra\n\n") || !strings.HasSuffix(stderr, "USAGE\n") {
			t.Fatalf("stderr=%q, want error line then usage", stderr)
		}
	})

	t.Run("no flags passes through", func(t *testing.T) {
		t.Parallel()
		code, handled, stdout, stderr := act(t, nil, "auto")
		if handled || code != 0 {
			t.Fatalf("code=%d handled=%v, want 0/false", code, handled)
		}
		if stdout != "" || stderr != "" {
			t.Fatalf("stdout=%q stderr=%q, want both empty", stdout, stderr)
		}
	})
}
