package migration

import (
	"strings"
	"unicode/utf8"
)

// sanitizeInvalidUTF8 replaces every invalid UTF-8 byte with U+FFFD while
// preserving valid runes (including a genuine U+FFFD) and the valid text
// that follows a bad byte. encoding/json would mangle invalid bytes to
// U+FFFD anyway; doing it here makes the text handler, JSON output, and
// log scrapers agree on the same bytes.
func sanitizeInvalidUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	// strings.ToValidUTF8 follows the Unicode substitution rule: a run
	// of invalid bytes (each \xff, \xfe, or a truncated lead+continuations)
	// collapses to a single U+FFFD, while a lone bad byte between valid
	// runes also yields one. This is stdlib-maintained and matches what
	// JSON consumers expect; the alternative (one U+FFFD per byte via a
	// range loop) inflates mojibake runs and differs per consumer.
	return strings.ToValidUTF8(s, "�")
}
