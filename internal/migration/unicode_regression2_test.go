package migration

import "testing"

// TestSanitizeCapturedOptValueNonASCIIKey pins ASCII-only key folding:
// a key spelled with a dotted İ (U+0130, Unicode-lowercase "i") must
// not fold into script=/file=, matching QEMU's byte-exact ASCII names.
func TestSanitizeCapturedOptValueNonASCIIKey(t *testing.T) {
	t.Parallel()
	if got := sanitizeCapturedOptValue("SCRİPT=/tmp/evil.sh", cmdlineRewrite{}); got != "SCRİPT=/tmp/evil.sh" {
		t.Fatalf("SCRİPT key folded: got %q, want untouched part", got)
	}
	if got := sanitizeCapturedOptValue("SCRIPT=/tmp/evil.sh", cmdlineRewrite{}); got != "script=no" {
		t.Fatalf("SCRIPT key not forced off: got %q, want script=no", got)
	}
	if got := sanitizeCapturedOptValue("FİLE=/etc/shadow", cmdlineRewrite{}); got != "FİLE=/etc/shadow" {
		t.Fatalf("FİLE key folded: got %q, want untouched part", got)
	}
}
