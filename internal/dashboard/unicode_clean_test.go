package dashboard

import (
	"net/http"
	"testing"
)

// A form identity value pasted as BOM+tab+value or tab+BOM+value hides
// the BOM U+FEFF behind whitespace Go TrimSpace does not fold it
// through (U+FEFF is not a Go space, though JS trim folds it). The
// old stripBOM-then-TrimSpace order left "\tkube-system" or a leading
// BOM for the validator while the browser showed a clean value.
// cleanFormValues must expose and strip the BOM whichever side the
// whitespace sat on, and must not strip interior BOMs.
func TestCleanFormValues_BOMAroundWhitespace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"\ufeffkube-system", "kube-system"},
		{"\ufeff\tkube-system", "kube-system"},
		{"\t\ufeffkube-system", "kube-system"},
		{" \ufeff kube-system ", "kube-system"},
		{"kube-system", "kube-system"},
		{"ku\ufeffbe-system", "ku\ufeffbe-system"},
	} {
		r := &http.Request{PostForm: map[string][]string{"source_pod_namespace": {tc.in}}}
		cleanFormValues(r)
		got := r.PostForm["source_pod_namespace"][0]
		if got != tc.want {
			t.Fatalf("cleanFormValues(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Non-identity fields keep interior content byte-identical except for
// the single leading BOM strip they already had.
func TestCleanFormValues_NonIdentityPreservesInterior(t *testing.T) {
	t.Parallel()
	r := &http.Request{PostForm: map[string][]string{"image": {"\ufeffkatamaran:dev"}}}
	cleanFormValues(r)
	if got := r.PostForm["image"][0]; got != "katamaran:dev" {
		t.Fatalf("non-identity BOM strip = %q, want %q", got, "katamaran:dev")
	}
}

// A BOM-headed allowlist entry (env saved from a BOM editor) must match
// its namespace instead of failing DNS-1123 validation at startup, and
// the candidate side canonicalizes identically, so byte equality never
// splits twins of one namespace. Mirrors SameNode.
func TestNamespaceScope_CanonicalizesBOMAndNFD(t *testing.T) {
	t.Parallel()
	scope, err := newNamespaceScope("\ufeffteam-a, team-b", true)
	if err != nil {
		t.Fatalf("newNamespaceScope(BOM-headed) = %v, want no error", err)
	}
	if !scope.allows("team-a") {
		t.Fatal("BOM-stripped entry must allow its namespace")
	}
	if !scope.allows("\ufeffteam-a") {
		t.Fatal("BOM-headed candidate must canonicalize to the entry")
	}
	if !scope.allows("\ufeff\t\ufeffteam-a") {
		t.Fatal("BOM+tab+BOM candidate must canonicalize to the entry")
	}
	if scope.allows("team-c") {
		t.Fatal("canonicalization must not widen the allowlist")
	}
	if got := canonicalNamespace("cafe\u0301"); got != "caf\u00e9" {
		t.Fatalf("canonicalNamespace(NFD) = %q, want NFC", got)
	}
	if canonicalNamespace("team-a") != "team-a" {
		t.Fatal("canonicalNamespace must be identity on ASCII")
	}
}
