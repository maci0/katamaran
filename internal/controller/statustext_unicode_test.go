package controller

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// The namespace pin compares under NFC: an NFD spelling (macOS client)
// of the CR's own namespace denotes the same namespace the apiserver
// registered NFC, so it must pin and be stored canonicalized — a
// raw-byte compare rejected the CR's own pod as foreign, and a verbatim
// store would miss later Gets keyed on the NFC spelling.
func TestSpecToRequestNFDNamespacePins(t *testing.T) {
	t.Parallel()
	obj := map[string]any{"spec": map[string]any{
		"sourcePod": map[string]any{"namespace": "cafe\u0301", "name": "cafe\u0301-vm"},
		"destPod":   map[string]any{"namespace": "cafe\u0301", "name": "cafe\u0301-dest"},
		"image":     "y",
	}}
	req, err := specToRequest(obj, "caf\u00e9")
	if err != nil {
		t.Fatalf("NFD twin of CR namespace rejected: %v", err)
	}
	if got := req.SourcePod.Namespace; got != "caf\u00e9" {
		t.Fatalf("SourcePod.Namespace = %q, want NFC %q", got, "caf\u00e9")
	}
	if got := req.SourcePod.Name; got != "caf\u00e9-vm" {
		t.Fatalf("SourcePod.Name = %q, want NFC %q", got, "caf\u00e9-vm")
	}
	if req.DestPod == nil || req.DestPod.Namespace != "caf\u00e9" || req.DestPod.Name != "caf\u00e9-dest" {
		t.Fatalf("DestPod = %+v, want NFC default/café-dest twin", req.DestPod)
	}
	// A genuinely foreign namespace still rejects under NFC compare.
	obj["spec"].(map[string]any)["sourcePod"] = map[string]any{"namespace": "kube\u0301-system", "name": "p"}
	if _, err := specToRequest(obj, "caf\u00e9"); err == nil {
		t.Fatal("foreign namespace accepted, want rejection")
	}
}

// Status error text originates from node-local bytes that need not be
// valid UTF-8 and can be unbounded; sanitizeStatusText must replace
// invalid bytes with U+FFFD and cap at maxStatusTextBytes without
// splitting a rune or orphaning a combining-mark cluster tail.
func TestSanitizeStatusTextInvalidAndLong(t *testing.T) {
	t.Parallel()
	got := sanitizeStatusText("\xff" + strings.Repeat("é", 20000))
	if !utf8.ValidString(got) {
		t.Fatal("sanitized status text is not valid UTF-8")
	}
	if len(got) > maxStatusTextBytes {
		t.Fatalf("len = %d, want <= %d", len(got), maxStatusTextBytes)
	}
	if !strings.Contains(got, "\uFFFD") {
		t.Fatal("invalid byte was not replaced with U+FFFD")
	}
	// Combining cluster straddling the cap: base "e" at cap-1 with its
	// mark beyond must drop together, not leave a bare "e".
	got2 := sanitizeStatusText(strings.Repeat("a", maxStatusTextBytes-1) + "e\u0301" + "zzz")
	if strings.HasSuffix(got2, "e") {
		t.Fatalf("orphaned base at cap: ...%q", got2[len(got2)-4:])
	}
	if !utf8.ValidString(got2) {
		t.Fatal("cluster-cut status text is not valid UTF-8")
	}
	// Short valid text passes through unchanged.
	if got3 := sanitizeStatusText("boom: connection refused"); got3 != "boom: connection refused" {
		t.Fatalf("short valid text = %q, want unchanged", got3)
	}
}
