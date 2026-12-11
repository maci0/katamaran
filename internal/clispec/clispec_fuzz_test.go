package clispec

import (
	"bytes"
	"slices"
	"strings"
	"testing"
)

// FuzzTakeOutputAndGate drives arbitrary argv slices through the shared
// -o/--output pre-parse (takeOutput with and without value flags) and the
// full Gate dispatch. This is the first parser every katamaran binary runs
// on untrusted CLI input: a token spelled like the output flag inside
// another flag's value must stay a value (value-flag skipping), a bad
// value must fail closed, and the mode a caller acts on must never leave
// the declared enum.
// Invariants: never panics; mode is always auto, text, or json (a bad
// value preserves an earlier valid mode and yields nil rest); with no
// bad value the rest is exactly the input with output tokens removed
// (a subsequence, and a fixed point of a second takeOutput); Gate agrees
// with takeOutput on the doc's value flags modulo the bare-command
// prefix strip, and only ever returns exit code 0 handled or 2.
func FuzzTakeOutputAndGate(f *testing.F) {
	seeds := [][]string{
		{"-o", "json", "version"},
		{"--output=json", "version"},
		{"-oJSON", "version"},
		{"-output", "json", "version"},
		{"--mode", "-o", "json"},
		{"--mode", "--output", "-o", "json"},
		{"--mode=-o", "-o", "json"},
		{"--force", "-o", "json"},
		{"-o"},
		{"--output"},
		{"-o", "bogus"},
		{"-o", "json", "-o", "bogus"},
		{"--", "-o", "json"},
		{"run", "--help"},
		{"run", "-o", "json"},
		{"help"},
		{"help", "schema"},
		{"help", "schema", "run"},
		{"help", "bogus"},
		{"schema"},
		{"schema", "run"},
		{"schema", "-h"},
		{"version"},
		{"version", "--help"},
		{"version", "extra"},
		{"-o", "İ", "version"},
		{"-o", "json\x00", "version"},
		{"--output=", "version"},
		{"-ojson"},
		{"--mode", "-o"},
		{},
		{""},
		{"-"},
		{"---output=json"},
	}
	for _, s := range seeds {
		f.Add(strings.Join(s, "\x00"))
	}

	isMode := func(m string) bool { return m == "auto" || m == "text" || m == "json" }
	subsequence := func(sub, full []string) bool {
		for _, tok := range full {
			if len(sub) > 0 && sub[0] == tok {
				sub = sub[1:]
			}
		}
		return len(sub) == 0
	}

	f.Fuzz(func(t *testing.T, joined string) {
		args := []string{}
		if joined != "" {
			args = strings.Split(joined, "\x00")
		}
		mode, rest, bad := takeOutput(args, nil)
		if !isMode(mode) {
			t.Fatalf("takeOutput(%q): mode %q outside auto|text|json", args, mode)
		}
		if bad != "" {
			if rest != nil {
				t.Fatalf("takeOutput(%q): bad %q but rest=%q, want nil", args, bad, rest)
			}
		} else {
			if !subsequence(rest, args) {
				t.Fatalf("takeOutput(%q): rest %q is not input minus output tokens", args, rest)
			}
			mode2, rest2, bad2 := takeOutput(rest, nil)
			if bad2 != "" || mode2 != "auto" || !slices.Equal(rest2, rest) {
				t.Fatalf("takeOutput(%q) not a fixed point: rest %q re-parses to mode=%s rest=%q bad=%q",
					args, rest, mode2, rest2, bad2)
			}
		}

		doc := testDoc()
		doc.ValueFlags = []string{"mode"}
		var stdout, stderr bytes.Buffer
		gMode, gRest, code, handled := Gate(args, &stdout, &stderr, "widget", "v0.8.0", doc)
		if !isMode(gMode) {
			t.Fatalf("Gate(%q): mode %q outside auto|text|json", args, gMode)
		}
		if handled {
			if code != 0 && code != 2 {
				t.Fatalf("Gate(%q): handled with code %d, want 0 or 2", args, code)
			}
			return
		}
		if code != 0 {
			t.Fatalf("Gate(%q): unhandled with code %d, want 0", args, code)
		}
		// Differential check: Gate's rest must equal takeOutput's rest
		// with the doc's value flags, modulo stripping the bare "run"
		// command word.
		wantMode, wantRest, wantBad := takeOutput(args, doc.ValueFlags)
		if wantBad != "" || gMode != wantMode {
			t.Fatalf("Gate(%q): mode=%s bad=%q, takeOutput mode=%s bad=%q", args, gMode, wantBad, wantMode, wantBad)
		}
		if len(wantRest) > 0 && wantRest[0] == "run" {
			wantRest = wantRest[1:]
		}
		if !slices.Equal(gRest, wantRest) {
			t.Fatalf("Gate(%q): unhandled rest %q, takeOutput-derived %q", args, gRest, wantRest)
		}
	})
}
