package clispec

import "testing"

// TestTakeOutputRejectsNonASCIIFold pins the protocol-enum convention:
// ASCII-only folding, so a spelling with a dotted İ (U+0130), whose
// Unicode lowercase is "i", must not fold into a valid enum token.
func TestTakeOutputRejectsNonASCIIFold(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"İ", "JSȮN", "jsön", "ｊｓｏｎ"} {
		if _, _, bad := TakeOutput([]string{"--output=" + v}); bad == "" {
			t.Errorf("TakeOutput(--output=%q) accepted, want rejection", v)
		}
	}
	for _, v := range []string{"JSON", "Text", "AUTO", "json"} {
		mode, _, bad := TakeOutput([]string{"--output=" + v})
		if bad != "" {
			t.Errorf("TakeOutput(--output=%q) rejected: %s", v, bad)
		}
		if mode == "auto" && v != "AUTO" && v != "auto" {
			t.Errorf("TakeOutput(--output=%q) mode=%q", v, mode)
		}
	}
}
