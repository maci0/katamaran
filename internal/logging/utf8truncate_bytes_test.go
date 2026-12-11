package logging

import (
	"strings"
	"testing"
)

// TestTruncateUTF8PrefixBytesMatchesString pins the byte twin to the
// string version on the cluster cases logWriter exercises, including an
// empty input (unsafe.StringData nil path) and a negative cap.
func TestTruncateUTF8PrefixBytesMatchesString(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in  string
		max int
	}{
		{"héllo tail", 100},
		{"hello world", 5},
		{"xxxxétail", 5},
		{"xxxxétail", 6},
		{"xxxxxxx\U0001F468‍\U0001F469tail", 11},
		{"xxxx\U0001F1FA\U0001F1F8tail", 8},
		{"xxxx\U0001F44D\U0001F3Fdtail", 8},
		{"", 10},
		{"abc", -3},
		{"abc", 0},
		{strings.Repeat("x", 5000) + "é" + strings.Repeat("y", 100), 4096},
	} {
		want := TruncateUTF8Prefix(tc.in, tc.max)
		if got := tc.in[:TruncateUTF8PrefixBytes([]byte(tc.in), tc.max)]; got != want {
			t.Fatalf("Bytes(%q, %d) = %q, want %q", tc.in, tc.max, got, want)
		}
		// Empty string through the string entry point must not panic.
		if tc.in == "" && TruncateUTF8Prefix("", tc.max) != "" {
			t.Fatalf("empty truncate = %q, want empty", TruncateUTF8Prefix("", tc.max))
		}
	}
}
