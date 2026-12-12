package migcontract

import (
	"strings"
	"testing"
)

// FuzzMigcontractValidators drives operator/CR-controlled identity values
// (namespace, pod name, tap interface, netns path, drive ID) through the
// leaf validators every layer shares. An accepted value must stay inside
// its documented alphabet and length, and acceptance implies the NFC
// spelling accepts too: a stored NFD identity must not compare unequal at
// one layer and equal at another (the namespace-scope and pod-ref splits
// the NFC folds in ValidateDNSLabel/ValidateDNSSubdomain exist to prevent).
func FuzzMigcontractValidators(f *testing.F) {
	seeds := []string{
		"default", "kube-system", "my.pod-1", "tap0_kata", "veth1234abc",
		"/proc/1234/ns/net", "/var/run/netns/blue", "drive-virtio-disk0",
		"", ".", "..", "-lead", "trail-", "a..b", "Bad_Ns", "a/b", "a b",
		"café", "café", "eth0;rm -rf /", "tap$(id)", "/proc/../etc/passwd",
		"/proc/1/ns/net\x00evil", "drive:colon",
		strings.Repeat("a", maxDNS1123Len), strings.Repeat("a", maxDNS1123Len+1),
		strings.Repeat("a", 300), strings.Repeat("é", 200),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		if ValidateDNSLabel(s) {
			if len(s) > maxDNS1123Len || s == "" {
				t.Fatalf("accepted DNS label %q outside length bounds", s)
			}
			// Accepted values are pure ASCII DNS-1123: no byte outside
			// [a-z0-9-] may appear, whatever the input's encoding.
			for i := 0; i < len(s); i++ {
				c := s[i]
				if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
					t.Fatalf("accepted DNS label %q contains forbidden byte %q", s, c)
				}
			}
			if s[0] == '-' || s[len(s)-1] == '-' {
				t.Fatalf("accepted DNS label %q starts or ends with hyphen", s)
			}
		}
		if ValidateDNSSubdomain(s) {
			if len(s) > maxDNS1123Len || s == "" {
				t.Fatalf("accepted DNS subdomain %q outside length bounds", s)
			}
			for i := 0; i < len(s); i++ {
				c := s[i]
				if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
					t.Fatalf("accepted DNS subdomain %q contains forbidden byte %q", s, c)
				}
			}
			for _, label := range strings.Split(s, ".") {
				if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
					t.Fatalf("accepted DNS subdomain %q has empty or hyphen-edged label %q", s, label)
				}
			}
		}
		if err := ValidateTapIface(s); err == nil {
			if len(s) < 1 || len(s) > 15 {
				t.Fatalf("accepted tap iface %q outside 1-15 byte bounds", s)
			}
			for i := 0; i < len(s); i++ {
				c := s[i]
				ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
					c == '.' || c == '_' || c == '@' || c == ':' || c == '-'
				if i == 0 {
					ok = c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
				}
				if !ok {
					t.Fatalf("accepted tap iface %q contains forbidden byte %q", s, c)
				}
			}
		}
		if err := ValidateTapNetns(s); err == nil {
			if strings.Contains(s, "..") || len(s) > maxNetnsPathLen || !strings.HasPrefix(s, "/") {
				t.Fatalf("accepted netns path %q violates length/traversal/absolute rule", s)
			}
			for i := 0; i < len(s); i++ {
				c := s[i]
				ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
					c == '/' || c == '_' || c == '.' || c == '-'
				if i == 1 {
					ok = c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
				}
				if !ok {
					t.Fatalf("accepted netns path %q contains forbidden byte %q", s, c)
				}
			}
		}
		if err := ValidateDriveID(s); err == nil {
			if len(s) < 1 || len(s) > 256 {
				t.Fatalf("accepted drive ID %q outside 1-256 byte bounds", s)
			}
			for i := 0; i < len(s); i++ {
				c := s[i]
				ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
					c == '.' || c == '_' || c == '-'
				if i == 0 {
					ok = c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
				}
				if !ok {
					t.Fatalf("accepted drive ID %q contains forbidden byte %q", s, c)
				}
			}
		}
		// Duplicate detection must agree with the single-ID gate: two
		// copies of an accepted ID are a duplicate, never a pass.
		if err := ValidateDriveID(s); err == nil {
			if err := ValidateDriveIDs([]string{s, s}); err == nil {
				t.Fatalf("ValidateDriveIDs accepted duplicate %q twice", s)
			}
		}
	})
}
