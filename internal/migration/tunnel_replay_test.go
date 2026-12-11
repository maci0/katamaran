package migration

import (
	"encoding/hex"
	"testing"
)

// TestGenerateTunnelNameWith_ScriptedSourceReplayIdentical pins the
// tunnel-name seam: with a scripted source, the same script mints the
// same interface name on both runs. crypto/rand is the one input
// synctest cannot virtualize, so an unscripted replay previously minted
// a different host-visible interface name each run.
func TestGenerateTunnelNameWith_ScriptedSourceReplayIdentical(t *testing.T) {
	t.Parallel()
	run := func() string {
		src := func() (string, error) {
			return tunnelNameFromBytes([]byte{0xde, 0xad, 0xbe, 0xef, 0x01}), nil
		}
		name, err := generateTunnelNameWith(src)
		if err != nil {
			t.Fatalf("generateTunnelNameWith: %v", err)
		}
		return name
	}
	first, second := run(), run()
	if first != second {
		t.Fatalf("scripted tunnel name diverged across replays: %q vs %q", first, second)
	}
	want := tunnelPrefix + hex.EncodeToString([]byte{0xde, 0xad, 0xbe, 0xef, 0x01})
	if first != want {
		t.Fatalf("tunnel name = %q, want scripted %q", first, want)
	}
	if len(first) > 15 {
		t.Fatalf("tunnel name %q exceeds 15 chars (IFNAMSIZ-1)", first)
	}
	// Nil source falls back to production entropy (well-formed name).
	fallback, err := generateTunnelNameWith(nil)
	if err != nil {
		t.Fatalf("generateTunnelNameWith(nil): %v", err)
	}
	if len(fallback) != len(want) {
		t.Fatalf("fallback tunnel name = %q, want %d-char production name", fallback, len(want))
	}
}
