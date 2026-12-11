package clispec

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestGateHelpTopicsAndVersionHelp(t *testing.T) {
	usage := func(w io.Writer) { _, _ = io.WriteString(w, "full help\n") }
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"help main command", []string{"help", "run"}},
		{"help helpflag topic", []string{"help", "--help"}},
		{"version helpflag", []string{"version", "--help"}},
		{"version short help", []string{"version", "-h"}},
		{"schema run helpflag", []string{"schema", "run", "--help"}},
		{"bare command helpflag", []string{"run", "--help"}},
		{"bare command short help", []string{"run", "-h"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			_, _, code, handled := Gate(tc.args, &stdout, &stderr, "widget", "v0.8.0", testDoc(), usage)
			if !handled || code != 0 || stderr.Len() != 0 || stdout.Len() == 0 {
				t.Fatalf("code=%d handled=%v stdout=%q stderr=%q", code, handled, stdout.String(), stderr.String())
			}
		})
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"schema nope helpflag", []string{"schema", "nope", "--help"}, "unknown command: nope"},
		{"version extra", []string{"version", "extra"}, "usage: widget version"},
		{"help run extra", []string{"help", "run", "extra"}, "unexpected arguments: extra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			_, _, code, _ := Gate(tc.args, &stdout, &stderr, "widget", "v0.8.0", testDoc(), usage)
			if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("code=%d stdout=%q stderr=%q, want %q", code, stdout.String(), stderr.String(), tc.want)
			}
		})
	}
}
