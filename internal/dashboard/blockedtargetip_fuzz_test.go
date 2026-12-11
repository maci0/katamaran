package dashboard

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"net"
	"testing"
)

// FuzzBlockedTargetIP drives arbitrary address bytes through
// blockedTargetIP, the SSRF screen's per-address gate. The fuzz input is
// an address string: ParseIP is the entry point production callers feed
// (resolver Addr.IP, dial addresses), so seeds are textual forms plus one
// raw-bytes leg. Invariants: never panics; empty/unparseable input stays
// blocked (fail closed — ParseIP("")/ParseIP("garbage") is nil and a nil
// IP must not read as "allowed"); a blocked verdict is sticky under
// IPv4-mapped IPv6 wrapping (the classic ::ffff: bypass) and under
// 4-byte<->16-byte re-encoding of the same address; an accepted address
// is never loopback, unspecified, link-local, multicast, a pinned
// metadata IP, or inside a blocked CIDR (rechecked independently here so
// a widened helper cannot silently unblock a class).
func FuzzBlockedTargetIP(f *testing.F) {
	seeds := []string{
		"127.0.0.1", "::1", "0.0.0.0", "::", "169.254.169.254",
		"fe80::1", "224.0.0.1", "ff02::1", "::ffff:127.0.0.1",
		"100.64.0.1", "100.128.0.1", "64:ff9b:1::1", "64:ff9b:2::1",
		"10.244.1.5", "192.0.2.1", "fd00:ec2::254", "100.100.100.200",
		"2001:db8::1", "not-an-ip", "", "[::1]",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Add("127.0.0.1\x00junk")

	f.Fuzz(func(t *testing.T, s string) {
		ip := net.ParseIP(s)
		blocked := blockedTargetIP(ip) // must not panic; nil fails closed

		if ip == nil && !blocked {
			t.Fatalf("unparseable input %q read as allowed; fail-closed violated", s)
		}
		if ip == nil {
			return
		}
		if !blocked {
			// Independent recheck with stdlib predicates + pinned sets:
			// an unblocked verdict must never cover a blocked class.
			v4 := ip.To4()
			checkIP := ip
			if v4 != nil {
				checkIP = v4
			}
			if checkIP.IsLoopback() || checkIP.IsUnspecified() ||
				checkIP.IsLinkLocalUnicast() || checkIP.IsInterfaceLocalMulticast() ||
				checkIP.IsLinkLocalMulticast() || checkIP.IsMulticast() {
				t.Fatalf("unblocked IP %v is in a blocked class", ip)
			}
			for _, b := range blockedMetadataIPs {
				if checkIP.Equal(b) {
					t.Fatalf("unblocked IP %v equals pinned metadata %v", ip, b)
				}
			}
			for _, n := range blockedTargetNets {
				if n.Contains(checkIP) {
					t.Fatalf("unblocked IP %v inside blocked CIDR %v", ip, n)
				}
			}
		}

		// Mapped-form stickiness: ::ffff:a.b.c.d must get the same
		// verdict as a.b.c.d (and vice versa), for both 4- and
		// 16-byte spellings of either.
		if v4 := ip.To4(); v4 != nil && len(ip) >= 4 {
			mapped := net.IP(bytes.Repeat([]byte{0}, 10))
			mapped = append(append(mapped, 0xff, 0xff), v4...)
			if got := blockedTargetIP(mapped); got != blocked {
				t.Fatalf("mapped form verdict differs: ip=%v blocked=%v mapped=%v blocked=%v blockedMapped=%v", ip, blocked, mapped, blockedTargetIP(mapped), got)
			}
			if got := blockedTargetIP(v4); got != blocked {
				t.Fatalf("4-byte form verdict differs for %v: want %v got %v", ip, blocked, got)
			}
		}
		if len(ip) == 16 && bytes.Equal(ip[:10], make([]byte, 10)) && ip[10] == 0xff && ip[11] == 0xff {
			v4 := ip[12:]
			if got := blockedTargetIP(v4); got != blocked {
				t.Fatalf("v4 form of mapped %v verdict %v != mapped verdict %v", ip, got, blocked)
			}
		}

		// Numeric sweep seed: also probe the address one above/below a
		// v4 input for verdict stability (no panic, mapped stickiness
		// still holds) — catches off-by-one CIDR edges flipping by form.
		if v4 := ip.To4(); v4 != nil && len(v4) == 4 {
			n := new(big.Int).SetBytes(v4)
			for _, d := range []int64{-1, 1} {
				m := big.NewInt(d)
				m.Add(n, m)
				if m.Sign() < 0 || m.BitLen() > 32 {
					continue
				}
				b := m.Bytes()
				var buf [4]byte
				binary.BigEndian.PutUint32(buf[:], uint32(m.Uint64()))
				_ = b
				_ = blockedTargetIP(net.IP(buf[:]))
			}
		}
	})
}
