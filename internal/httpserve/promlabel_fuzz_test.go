package httpserve

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzPromLabelValue hammers PromLabelValue with arbitrary bytes. The
// input is a CR/dashboard-controlled migration id or phase rendered into
// a Prometheus scrape: output carrying a Go %q \xNN escape, an unescaped
// quote/newline/backslash, or invalid UTF-8 makes Prometheus reject the
// whole exposition and blinds both metrics listeners. Invariants: output
// is valid UTF-8, wrapped in one pair of quotes, carries no \x escape and
// no literal newline, and unescapes (Prometheus \\, \", \n only) back to
// the UTF-8-sanitized input.
func FuzzPromLabelValue(f *testing.F) {
	for _, seed := range []string{
		`a"b`, `a\b`, "a\nb", "café", "", `"`, `\`, "\n", "a\x01b", "bad\xff", "tab\t",
		`\"`, `\\n`, "\r\n", strings.Repeat("\\\"", 20),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, v string) {
		got := PromLabelValue(v)
		if !utf8.ValidString(got) {
			t.Fatalf("PromLabelValue(%q) = %q invalid UTF-8", v, got)
		}
		// An unescaped \x (single backslash + x) is the Go %q escape
		// Prometheus rejects; an escaped \\x (literal backslash + x in
		// the input) is valid and must not trip this check. The full
		// escape scan below rejects any other single-backslash escape.
		for i := 1; i+1 < len(got); i++ {
			if got[i] == '\\' && got[i+1] == 'x' && got[i-1] != '\\' {
				t.Fatalf("PromLabelValue(%q) = %s contains Go-only \\x escape", v, got)
			}
		}
		if len(got) < 2 || got[0] != '"' || got[len(got)-1] != '"' {
			t.Fatalf("PromLabelValue(%q) = %q not wrapped in quotes", v, got)
		}
		if strings.Contains(got[1:len(got)-1], "\n") {
			t.Fatalf("PromLabelValue(%q) = %q contains a literal newline", v, got)
		}
		// Unescape with only the three Prometheus escapes; any other
		// backslash sequence (or a trailing lone backslash) means an
		// unescaped quote/backslash/codepoint leaked through.
		inner := got[1 : len(got)-1]
		var out strings.Builder
		for i := 0; i < len(inner); i++ {
			switch inner[i] {
			case '\\':
				if i+1 >= len(inner) {
					t.Fatalf("PromLabelValue(%q) = %q ends in lone backslash", v, got)
				}
				switch inner[i+1] {
				case '\\':
					out.WriteByte('\\')
				case '"':
					out.WriteByte('"')
				case 'n':
					out.WriteByte('\n')
				default:
					t.Fatalf("PromLabelValue(%q) = %q contains non-Prometheus escape \\%c", v, got, inner[i+1])
				}
				i++
			case '"':
				t.Fatalf("PromLabelValue(%q) = %q contains unescaped quote", v, got)
			default:
				out.WriteByte(inner[i])
			}
		}
		if want := strings.ToValidUTF8(v, "�"); out.String() != want {
			t.Fatalf("PromLabelValue(%q) round-trip = %q, want sanitized %q", v, out.String(), want)
		}
	})
}
