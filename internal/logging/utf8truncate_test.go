package logging

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateUTF8Prefix(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"shorter than cap unchanged", "héllo", 100, "héllo"},
		{"exact cap unchanged", "hello", 5, "hello"},
		{"plain ascii", "hello world", 5, "hello"},
		{"mid-rune dropped", strings.Repeat("x", 4) + "é" + "tail", 5, "xxxx"},
		{"rune ending at cap kept", strings.Repeat("x", 3) + "é" + "tail", 5, "xxxé"},
		{"combining mark not orphaned from base", strings.Repeat("x", 4) + "e\u0301" + "tail", 5, "xxxx"},
		{"complete combining cluster kept", strings.Repeat("x", 3) + "e\u0301" + "tail", 6, "xxxe\u0301"},
		{"dangling ZWJ dropped with emoji", strings.Repeat("x", 7) + "\U0001F468\u200d\U0001F469" + "tail", 11, "xxxxxxx"},
		{"complete ZWJ family kept", strings.Repeat("x", 2) + "\U0001F468\u200d\U0001F469\u200d\U0001F467" + "tail", 2 + 4 + 3 + 4 + 3 + 4, "xx\U0001F468\u200d\U0001F469\u200d\U0001F467"},
		{"flag pair not split", strings.Repeat("x", 4) + "\U0001F1FA\U0001F1F8" + "tail", 8, "xxxx"},
		{"complete flag kept", strings.Repeat("x", 4) + "\U0001F1FA\U0001F1F8" + "tail", 12, "xxxx\U0001F1FA\U0001F1F8"},
		{"skin tone modifier not split from base", strings.Repeat("x", 4) + "\U0001F44D\U0001F3FD" + "tail", 8, "xxxx"},
		{"variation selector not split", strings.Repeat("x", 4) + "\u2764\uFE0F" + "tail", 7, "xxxx"},
		{"zero cap", "abc", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := TruncateUTF8Prefix(tc.in, tc.max)
			if got != tc.want {
				t.Fatalf("TruncateUTF8Prefix(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("result %q is not valid UTF-8", got)
			}
			if len(got) > tc.max {
				t.Fatalf("result %q exceeds cap %d", got, tc.max)
			}
		})
	}
}
