package migration

import (
	"net/netip"
	"strings"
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
	// Both-zoned case, dest-only case, and VM-only case must each reject
	// with that side's message. Asserting only err != nil here was false
	// confidence: deleting the dest-side zone branch (tunnel.go) still
	// passed the both-zoned case via the VM-side branch, letting a zoned
	// dest through to be embedded as "%eth0" in ip-tunnel/route commands.
	if err := validateTunnelAddrs(dest, vm); err == nil || !strings.Contains(err.Error(), "destination address must not carry a zone") {
		t.Fatalf("validateTunnelAddrs(%v, %v) = %v, want destination zone rejection", dest, vm, err)
	}
	if err := validateTunnelAddrs(dest, netip.MustParseAddr("fe80::2")); err == nil || !strings.Contains(err.Error(), "destination address must not carry a zone") {
		t.Fatalf("validateTunnelAddrs with zoned dest only = %v, want destination zone rejection", err)
	}
	if err := validateTunnelAddrs(netip.MustParseAddr("fe80::1"), vm); err == nil || !strings.Contains(err.Error(), "VM address must not carry a zone") {
		t.Fatalf("validateTunnelAddrs with zoned VM only = %v, want VM zone rejection", err)
	}
}
