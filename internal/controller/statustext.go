package controller

import (
	"strings"
	"unicode/utf8"

	"github.com/maci0/katamaran/internal/logging"
)

// maxStatusTextBytes bounds .status.message/.status.error. Error text
// originates from node-local bytes (child output, apiserver bodies) that
// need not be valid UTF-8 and can be unbounded; stored verbatim it would
// be mangled by the JSON encoder per-field in the patch and bloat the CR
// object. The cap is bytes (the stored-object budget), applied through
// logging.TruncateUTF8Prefix so the cut never splits a rune or orphans a
// combining/ZWJ cluster tail.
const maxStatusTextBytes = 4096

// sanitizeStatusText makes external error/message text safe to persist in
// a Migration CR status: invalid bytes become U+FFFD (preserving the
// valid text around them) and the result is capped at maxStatusTextBytes
// on a grapheme boundary.
func sanitizeStatusText(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	if len(s) > maxStatusTextBytes {
		s = logging.TruncateUTF8Prefix(s, maxStatusTextBytes)
	}
	return s
}
