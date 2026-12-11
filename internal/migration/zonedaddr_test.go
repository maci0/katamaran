package migration

import (
	"net/netip"
	"testing"
)

// TestValidateTunnelAddrsRejectsZoned pins that a zoned IPv6 address is
// rejected at the same validation every entry point shares. A zone is a
// host-local interface name: the destination node and the QEMU URI
// (formatQEMUHost) have no way to honor it, and Addr.String() would embed
// "%eth0" into the `ip tunnel` / route commands and the tcp:/nbd: URIs,
// which then fail deep inside the Job instead of at startup.
func TestValidateTunnelAddrsRejectsZoned(t *testing.T) {
	t.Parallel()
	dest := netip.MustParseAddr("fe80::1%eth0")
	vm := netip.MustParseAddr("fe80::2%eth0")
	if err := validateTunnelAddrs(dest, vm); err == nil {
		t.Fatalf("validateTunnelAddrs(%v, %v) = nil, want zone rejection", dest, vm)
	}
	// VM-side zone alone must also reject.
	if err := validateTunnelAddrs(netip.MustParseAddr("fd00::1"), vm); err == nil {
		t.Fatal("validateTunnelAddrs with zoned VM IP = nil, want zone rejection")
	}
}
