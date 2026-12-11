package dashboard

import (
	"expvar"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/maci0/katamaran/internal/httpserve"
)

// Prometheus label values may only escape backslash, quote and newline.
// Go %q emits \xNN for control/invalid bytes, which Prometheus rejects.
func TestPromLabelValueEscapesOnlyPrometheusEscapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{`a"b`, `"a\"b"`},
		{`a\b`, `"a\\b"`},
		{"a\nb", `"a\nb"`},
		{"café", `"café"`},
	} {
		if got := httpserve.PromLabelValue(tc.in); got != tc.want {
			t.Errorf("PromLabelValue(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{"a\x01b", "bad\xff", "tab\t"} {
		got := httpserve.PromLabelValue(bad)
		if !utf8.ValidString(got) {
			t.Errorf("PromLabelValue(%q) = %q invalid UTF-8", bad, got)
		}
		if strings.Contains(got, `\x`) {
			t.Errorf("PromLabelValue(%q) = %s contains Go-only \\x escape Prometheus rejects", bad, got)
		}
	}
}

// A captured outcome key carrying a newline/quote must not break the
// exposition line into a second (invalid) sample line.
func TestWritePromMapMetricSanitizesKey(t *testing.T) {
	t.Parallel()
	// Not expvar.NewMap: it publishes to the process-global registry and
	// panics on a duplicate name, so a -count=N rerun (or a parallel
	// sibling publishing the same name) crashes instead of testing. The
	// zero Map is fully usable and nothing reads it back from expvar.
	m := &expvar.Map{}
	m.Add("bad\"key\ninjected", 1)
	var b strings.Builder
	writePromMapMetric(&b, "test_metric", "help", "outcome", m)
	out := b.String()
	if strings.Contains(out, `\x`) {
		t.Fatalf("exposition contains Go escape: %q", out)
	}
	if strings.Count(out, "\n") != 3 {
		t.Fatalf("exposition has %d newlines, want 3 (HELP/TYPE/sample): %q", strings.Count(out, "\n"), out)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("exposition invalid UTF-8: %q", out)
	}
}

func TestStripBOM(t *testing.T) {
	t.Parallel()
	if got := stripBOM("\ufeffworker-a"); got != "worker-a" {
		t.Fatalf("stripBOM(BOM+worker) = %q, want worker-a", got)
	}
	if got := stripBOM("worker-a"); got != "worker-a" {
		t.Fatalf("stripBOM(plain) = %q", got)
	}
	// Only one BOM: a doubled BOM is not a file encoding marker.
	if got := stripBOM("\ufeff\ufeffworker-a"); got != "\ufeffworker-a" {
		t.Fatalf("stripBOM(double) = %q, want single strip", got)
	}
	if !validFormValue(stripBOM("\ufeffworker-a")) {
		t.Fatal("BOM-stripped value should pass validFormValue")
	}
	if validFormValue("\ufeffworker-a") {
		t.Fatal("raw BOM value must fail validFormValue (documents pre-strip rejection)")
	}
}
