package dashboard

import "testing"

// TestAppendLog_SanitizesInvalidUTF8 pins that an interior invalid byte
// is replaced with U+FFFD (valid suffix preserved) instead of reaching
// the JSON status payload raw, where only the encoder would mangle it.
func TestAppendLog_SanitizesInvalidUTF8(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"ok \xff tail-valid", "ok � tail-valid"},
		{"prefix-\xff\xfe-suffix", "prefix-�-suffix"},
	} {
		app := &App{}
		app.appendLog(tc.in)
		if got := app.migrationOutput[0]; got != tc.want {
			t.Errorf("appendLog(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestAppendLog_StripsTerminalEscapes pins that ANSI/OSC sequences and
// C0 controls scraped from a source pod log cannot reach the operator
// terminal (CLI) or spoof CR-overwrite log lines.
func TestAppendLog_StripsTerminalEscapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"ok \x1b[31mred\x1b[0m tail", "ok red tail"},
		{"a\x1b]8;;https://evil.example\x07click\x1b]8;;\x07b", "aclickb"},
		{"line\rOVERWRITE", "lineOVERWRITE"},
		{"bell\x07\x00\x7f end\tkept", "bell end\tkept"},
		{"unterminated \x1b[31", "unterminated "},
		{"osc-st \x1b]0;title\x1b\\after", "osc-st after"},
	} {
		app := &App{}
		app.appendLog(tc.in)
		if got := app.migrationOutput[0]; got != tc.want {
			t.Errorf("appendLog(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
