package logging

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzTruncateUTF8Prefix hammers TruncateUTF8Prefix with arbitrary bytes
// and caps. The input is untrusted log text (sandbox/QEMU child output,
// dashboard log lines) truncated before it is stored or shipped; a panic,
// an over-cap result, or a split grapheme cluster would corrupt the log
// stream of a long-lived daemon. Invariants: never panics; result is a
// prefix of the input (byte-exact for valid UTF-8 input); result fits the
// cap (negative caps clamp to 0); valid input yields valid UTF-8 output;
// the dropped cluster at the cap is never half-kept (no dangling
// combining mark / variation selector / skin-tone modifier / ZWJ /
// regional-indicator first half at the cut when the input was valid and
// the cut is strictly inside the input).
func FuzzTruncateUTF8Prefix(f *testing.F) {
	seeds := []struct {
		s   string
		max int
	}{
		{"héllo tail", 100},
		{"hello world", 5},
		{"xxxxé", 5},
		{"xxxxe\u0301tail", 5},
		{"xxxxe\u0301tail", 6},
		{"xxxxxxx\U0001F468\u200d\U0001F469tail", 11},
		{"xxxx\U0001F1FA\U0001F1F8tail", 8},
		{"xxxx\U0001F1FA\U0001F1F8tail", 12},
		{"xxxx\U0001F44D\U0001F3FDtail", 8},
		{"xxxx\u2764\uFE0Ftail", 7},
		{"abc", 0},
		{"abc", -3},
		{"", 0},
		{"", 10},
		{strings.Repeat("\U0001F468\u200d", 8), 13},
		{strings.Repeat("\U0001F1FA", 7), 9},
		{"\xff\xfe invalid \xc3\x28 tail", 8},
		{"e\u0301\u0302\u0303tail", 4},
	}
	for _, sd := range seeds {
		f.Add(sd.s, sd.max)
	}

	f.Fuzz(func(t *testing.T, s string, maxBytes int) {
		got := TruncateUTF8Prefix(s, maxBytes)
		capBytes := maxBytes
		if capBytes < 0 {
			capBytes = 0
		}
		if len(got) > capBytes {
			t.Fatalf("len(result)=%d exceeds cap %d (input %q, max %d)", len(got), capBytes, s, maxBytes)
		}
		if !strings.HasPrefix(s, got) {
			t.Fatalf("result %q is not a prefix of input %q", got, s)
		}
		if len(s) <= capBytes {
			if got != s {
				t.Fatalf("input within cap returned %q, want verbatim %q", got, s)
			}
			return
		}
		if !utf8.ValidString(s) {
			// Invalid input: only the prefix + cap invariants above are
			// promised (the leading cut loop stops at RuneError).
			return
		}
		if !utf8.ValidString(got) {
			t.Fatalf("valid input %q truncated to invalid UTF-8 %q", s, got)
		}
		if len(got) == len(s) {
			return
		}
		next, _ := utf8.DecodeRuneInString(s[len(got):])
		if IsClusterContinuation(next) || next == '\u200d' {
			t.Fatalf("cut inside grapheme cluster: input %q cap %d result %q next rune %U", s, maxBytes, got, next)
		}
		if len(got) > 0 {
			last, _ := utf8.DecodeLastRuneInString(got)
			if last == '\u200d' {
				t.Fatalf("result ends in ZWJ (dangling joiner): input %q cap %d result %q", s, maxBytes, got)
			}
			// A regional indicator at the cut with another RI next is a
			// split flag pair: got ends with an odd RI run.
			if isRegionalIndicator(next) && isRegionalIndicator(last) {
				count := 0
				for rest := got; len(rest) > 0; {
					r, size := utf8.DecodeLastRuneInString(rest)
					if !isRegionalIndicator(r) {
						break
					}
					count++
					rest = rest[:len(rest)-size]
				}
				if count%2 == 1 {
					t.Fatalf("cut inside regional-indicator pair: input %q cap %d result %q", s, maxBytes, got)
				}
			}
		}
	})
}
