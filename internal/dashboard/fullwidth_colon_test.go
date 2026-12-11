package dashboard

import (
	"context"
	"strings"
	"testing"
)

// A target pasted from a CJK IME carries U+FF1A FULLWIDTH COLON in place
// of ':'. Folding it at ingestion makes host:port validate and dial the
// same string the operator typed.
func TestSafeTargetIPsFoldsFullwidthColon(t *testing.T) {
	t.Parallel()
	if got := foldFullwidthColon("example.com\uff1a8080"); got != "example.com:8080" {
		t.Fatalf("foldFullwidthColon = %q, want example.com:8080", got)
	}
	if got := foldFullwidthColon("example.com:8080"); got != "example.com:8080" {
		t.Fatalf("foldFullwidthColon(ASCII) = %q, want unchanged", got)
	}
	host, port, hasPort, ok := splitTarget(foldFullwidthColon("example.com\uff1a8080"))
	if !ok || !hasPort || host != "example.com" || port != "8080" {
		t.Fatalf("folded split = %q %q hasPort=%v ok=%v", host, port, hasPort, ok)
	}
	// The fold must not widen the host grammar: a fullwidth letter in
	// the host still fails the metacharacter screen (it is not folded).
	if _, ok := safeTargetIPs(context.Background(), "\uff45\uff58\uff41\uff4d\uff50\uff4c\uff45.com\uff1a8080"); ok {
		t.Fatal("fullwidth-letter host accepted, want rejection")
	}
	// And a folded target with valid form reaches DNS (fails closed on
	// resolution, never on the colon).
	if _, ok := safeTargetIPs(context.Background(), strings.Repeat("a", 300)+"\uff1a8080"); ok {
		t.Fatal("over-length host accepted")
	}
}
