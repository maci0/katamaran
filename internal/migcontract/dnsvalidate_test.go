package migcontract

import (
	"strings"
	"testing"
)

// TestValidateDNSLabel pins the DNS-1123 label contract namespaces are
// checked against before any path or API use: a looser predicate would let
// "Bad_Ns" or "-lead" through as a namespace identity.
func TestValidateDNSLabel(t *testing.T) {
	t.Parallel()
	valid := []string{"default", "kube-system", "a", "a1", "my-ns-1", strings.Repeat("a", maxDNS1123Len)}
	for _, s := range valid {
		if !ValidateDNSLabel(s) {
			t.Errorf("ValidateDNSLabel(%q) = false, want true", s)
		}
	}
	invalid := []string{
		"", "Default", "bad_ns", "-lead", "trail-", "a..b", "a.b",
		"a/b", "a b", "café", "cafe\u0301", "-",
		strings.Repeat("a", maxDNS1123Len+1),
	}
	for _, s := range invalid {
		if ValidateDNSLabel(s) {
			t.Errorf("ValidateDNSLabel(%q) = true, want false", s)
		}
	}
}

// TestValidateDNSSubdomain pins the dot-separated DNS-1123 contract pod
// names are checked against: a label-only check would reject valid dotted
// pod names, and a missing dot-edge rule would accept "a..b" or ".a".
func TestValidateDNSSubdomain(t *testing.T) {
	t.Parallel()
	valid := []string{"pod-0", "a.b.c", "a", "my.pod-1", strings.Repeat("a", maxDNS1123Len)}
	for _, s := range valid {
		if !ValidateDNSSubdomain(s) {
			t.Errorf("ValidateDNSSubdomain(%q) = false, want true", s)
		}
	}
	invalid := []string{
		"", "Pod", "bad_ns", "-lead", "trail-", "a..b", ".a", "a.",
		"a.-b", "a.b-", "a/b", "a b", "café", "cafe\u0301",
		strings.Repeat("a", maxDNS1123Len+1),
	}
	for _, s := range invalid {
		if ValidateDNSSubdomain(s) {
			t.Errorf("ValidateDNSSubdomain(%q) = true, want false", s)
		}
	}
}
