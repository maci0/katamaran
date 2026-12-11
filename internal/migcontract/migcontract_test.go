package migcontract

import (
	"net/netip"
	"strings"
	"testing"
	"time"
)

// TestMigrateStatusTerminalSpellings pins the scraped terminal values to
// QEMU's query-migrate status spellings: the orchestrator ends a progress
// tail on these, and a drifted spelling would hang the tail until the
// Job-condition poll notices instead.
func TestMigrateStatusTerminalSpellings(t *testing.T) {
	t.Parallel()
	if MigrateStatusFailed != "failed" || MigrateStatusCancelled != "cancelled" {
		t.Fatalf("terminal statuses = %q/%q, want failed/cancelled",
			MigrateStatusFailed, MigrateStatusCancelled)
	}
}

func TestIPFamily(t *testing.T) {
	t.Parallel()
	if got := IPFamily(netip.MustParseAddr("10.0.0.1")); got != "IPv4" {
		t.Fatalf("got %q, want IPv4", got)
	}
	if got := IPFamily(netip.MustParseAddr("fd00::1")); got != "IPv6" {
		t.Fatalf("got %q, want IPv6", got)
	}
}

func TestValidateTapIface(t *testing.T) {
	t.Parallel()
	valid := []string{"eth0", "tap0_kata", "br-abc123", "lo", "veth1234abc", "ens3", "docker0", "a"}
	for _, name := range valid {
		if err := ValidateTapIface(name); err != nil {
			t.Errorf("expected %q to be valid, got: %v", name, err)
		}
	}
	invalid := []string{
		"",                 // empty
		".hidden",          // starts with dot
		"-flag",            // starts with hyphen
		"a234567890123456", // 16 chars, exceeds IFNAMSIZ-1
		"eth0;rm -rf /",    // shell injection
		"eth0\nlo",         // newline
		"tap$(id)",         // command substitution
		"/proc/1/ns/net",   // path, not interface name
		"eth0 lo",          // space
	}
	for _, name := range invalid {
		if err := ValidateTapIface(name); err == nil {
			t.Errorf("expected %q to be invalid", name)
		}
	}
}

func TestValidateTapNetns(t *testing.T) {
	t.Parallel()
	valid := []string{
		"/proc/1234/ns/net",
		"/proc/1/ns/net",
		"/var/run/netns/blue",
		"/run/netns/test-ns",
	}
	for _, path := range valid {
		if err := ValidateTapNetns(path); err != nil {
			t.Errorf("expected %q to be valid, got: %v", path, err)
		}
	}
	invalid := []string{
		"",                        // empty
		"relative/path",           // not absolute
		"/proc/../etc/passwd",     // path traversal
		"/proc/1/ns/net;id",       // shell injection
		"/proc/1/ns/net\x00evil",  // null byte
		"/proc/1/ns/net$(whoami)", // command substitution
		"/ space/in/path",         // space
	}
	for _, path := range invalid {
		if err := ValidateTapNetns(path); err == nil {
			t.Errorf("expected %q to be invalid", path)
		}
	}

	// Path length limit, in bytes: a multibyte rune cannot buy extra
	// headroom past the cap, and a path exactly at the cap still passes.
	atLimit := "/" + strings.Repeat("a", maxNetnsPathLen-1)
	if len(atLimit) != maxNetnsPathLen {
		t.Fatalf("test path is %d bytes, want %d", len(atLimit), maxNetnsPathLen)
	}
	if err := ValidateTapNetns(atLimit); err != nil {
		t.Errorf("path at the %d-byte cap was rejected: %v", maxNetnsPathLen, err)
	}
	long := "/" + strings.Repeat("a", maxNetnsPathLen)
	if err := ValidateTapNetns(long); err == nil {
		t.Error("expected overlong path to be rejected")
	}
	multibyte := "/" + strings.Repeat("é", maxNetnsPathLen/2)
	if err := ValidateTapNetns(multibyte); err == nil {
		t.Error("expected a multibyte path over the byte cap to be rejected")
	}
}

func TestValidateDriveID(t *testing.T) {
	t.Parallel()
	valid := []string{"drive-virtio-disk0", "drive0", "virtio-blk-pci0", "a", "mirror-drive-virtio-disk0"}
	for _, id := range valid {
		if err := ValidateDriveID(id); err != nil {
			t.Errorf("expected %q to be valid, got: %v", id, err)
		}
	}
	invalid := []string{
		"",                       // empty
		"-leading-hyphen",        // starts with hyphen
		".leading-dot",           // starts with dot
		"drive;rm -rf /",         // shell injection
		"drive$(id)",             // command substitution
		"drive id",               // space
		"drive\nid",              // newline
		"drive:colon",            // colon (NBD URI delimiter)
		strings.Repeat("a", 257), // too long
	}
	for _, id := range invalid {
		if err := ValidateDriveID(id); err == nil {
			t.Errorf("expected %q to be invalid", id)
		}
	}
}

// TestValidateDriveIDs covers the empty and duplicate rules the
// single-ID wrapper cannot express.
func TestValidateDriveIDs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		ids     []string
		wantErr string
	}{
		{"single", []string{"drive-virtio-disk0"}, ""},
		{"multiple", []string{"drive-virtio-disk0", "mirror-drive-virtio-disk0"}, ""},
		{"nil", nil, "at least one drive ID is required"},
		{"empty slice", []string{}, "at least one drive ID is required"},
		{"duplicate", []string{"drive0", "drive1", "drive0"}, `duplicate drive ID: "drive0"`},
		{"duplicate adjacent", []string{"drive0", "drive0"}, `duplicate drive ID: "drive0"`},
		{"invalid member", []string{"drive0", "bad id"}, `invalid drive ID: "bad id"`},
		{"invalid before duplicate", []string{"drive0", "bad id", "drive0"}, `invalid drive ID: "bad id"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateDriveIDs(tt.ids)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateDriveIDs(%v) = %v, want no error", tt.ids, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateDriveIDs(%v) = nil, want %q", tt.ids, tt.wantErr)
			}
			if err.Error() != tt.wantErr {
				t.Fatalf("ValidateDriveIDs(%v) = %q, want %q", tt.ids, err, tt.wantErr)
			}
		})
	}
}

// TestMigrationDurationBucket pins the shared histogram rungs both the
// controller and dashboard publish, including the negative clamp.
func TestMigrationDurationBucket(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{0, "lt_30s"},
		{29*time.Second + 999*time.Millisecond, "lt_30s"},
		{30 * time.Second, "lt_2m"},
		{119 * time.Second, "lt_2m"},
		{2 * time.Minute, "lt_10m"},
		{9*time.Minute + 59*time.Second, "lt_10m"},
		{10 * time.Minute, "lt_30m"},
		{29*time.Minute + 59*time.Second, "lt_30m"},
		{30 * time.Minute, "gte_30m"},
		{-time.Minute, "lt_30s"},
	} {
		if got := MigrationDurationBucket(tc.d); got != tc.want {
			t.Errorf("MigrationDurationBucket(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}
