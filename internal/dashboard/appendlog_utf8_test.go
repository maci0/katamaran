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
