package logging

import (
	"strings"
	"unicode"
	"unicode/utf8"
	"unsafe"
)

// TruncateUTF8Prefix returns the longest prefix of s whose byte length is
// at most maxBytes and that does not split a grapheme cluster. Cutting on
// a rune boundary alone leaves a dangling combining mark, emoji modifier,
// flag half, or ZWJ sequence tail when the byte cap lands inside a
// cluster: e.g. "e" + U+0301 kept without the mark reads as plain "e",
// and a family emoji cut after the ZWJ ends in an invisible joiner. The
// whole cluster straddling the cap is dropped instead.
//
// This is a deliberately small subset of UAX #29 grapheme segmentation
// covering the clusters that occur in log text: combining marks and
// variation selectors, emoji skin-tone modifiers, ZWJ chains, and
// regional-indicator pairs. It is not a full segmenter (no Indic
// conjunct, Hangul jamo, or extended pictographic lookahead rules).
func TruncateUTF8Prefix(s string, maxBytes int) string {
	return s[:TruncateUTF8PrefixBytes(unsafe.Slice(unsafe.StringData(s), len(s)), maxBytes)]
}

// TruncateUTF8PrefixBytes is TruncateUTF8Prefix over raw bytes: it returns
// the length of the longest prefix of buf (at most maxBytes) that does not
// split a grapheme cluster. Hot callers holding []byte (the child-output
// logWriter) stay allocation-free by working on lengths instead of
// converting buf to a string to learn where to cut. buf must not be
// mutated concurrently with the call.
func TruncateUTF8PrefixBytes(buf []byte, maxBytes int) int {
	if maxBytes < 0 {
		maxBytes = 0
	}
	if len(buf) <= maxBytes {
		return len(buf)
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(buf[cut]) {
		cut--
	}
	// Walk back over any cluster that straddles cut.
	for cut > 0 {
		prev, prevSize := utf8.DecodeLastRune(buf[:cut])
		if prev == utf8.RuneError && prevSize <= 1 {
			break
		}
		next, _ := utf8.DecodeRune(buf[cut:])
		if !joinsClusterBytes(prev, next, buf[:cut], cut) {
			break
		}
		cut -= prevSize
	}
	return cut
}

// joinsClusterBytes is the byte-prefix twin of joinsCluster (see
// TruncateUTF8PrefixBytes). prefix is buf[:cut] before prev is dropped,
// used to count preceding regional indicators.
func joinsClusterBytes(prev, next rune, prefix []byte, cut int) bool {
	switch {
	case next == '\u200d':
		// ZWJ attaches to the preceding cluster.
		return true
	case prev == '\u200d':
		// Rune after ZWJ continues the same cluster.
		return true
	case unicode.Is(unicode.Mn, next) || unicode.Is(unicode.Me, next) || unicode.Is(unicode.Mc, next):
		return true
	case next >= 0xfe00 && next <= 0xfe0f:
		// Variation selectors.
		return true
	case next >= 0x1f3fb && next <= 0x1f3ff:
		// Emoji skin-tone modifiers.
		return true
	case isRegionalIndicator(prev) && isRegionalIndicator(next):
		// Flags are RI pairs: an odd count of preceding RIs means prev
		// is the first half of a pair continued by next.
		count := 0
		for i := cut; i > 0; {
			r, size := utf8.DecodeLastRune(prefix[:i])
			if !isRegionalIndicator(r) {
				break
			}
			count++
			i -= size
		}
		return count%2 == 1
	}
	return false
}

func isRegionalIndicator(r rune) bool {
	return r >= 0x1f1e6 && r <= 0x1f1ff
}

// IsClusterContinuation reports whether r attaches to a preceding base
// rune in the same grapheme cluster (combining mark, variation
// selector, emoji modifier) for the cluster classes
// TruncateUTF8Prefix handles. ZWJ is handled by callers.
func IsClusterContinuation(r rune) bool {
	return unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Mc, r) ||
		(r >= 0xfe00 && r <= 0xfe0f) ||
		(r >= 0x1f3fb && r <= 0x1f3ff)
}

// SanitizeUTF8 replaces every run of invalid UTF-8 bytes with a single
// U+FFFD while preserving valid runes (including a genuine U+FFFD) and
// the valid text around bad bytes. encoding/json would mangle invalid
// bytes to U+FFFD anyway; doing it here makes text handlers, JSON
// output, and log scrapers agree on the same bytes instead of each
// consumer re-deciding.
func SanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}
