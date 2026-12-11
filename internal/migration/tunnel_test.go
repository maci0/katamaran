package migration

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

func TestGenerateTunnelName(t *testing.T) {
	t.Parallel()
	name, err := generateTunnelNameWith(nil)
	if err != nil {
		t.Fatalf("generateTunnelNameWith(nil): %v", err)
	}
	if !strings.HasPrefix(name, tunnelPrefix) {
		t.Fatalf("expected prefix %q, got %q", tunnelPrefix, name)
	}
	// Linux IFNAMSIZ is 16 (15 chars + null). Name must fit.
	if len(name) > 15 {
		t.Fatalf("tunnel name %q exceeds 15 chars (IFNAMSIZ-1)", name)
	}

	// Names should be unique.
	name2, err := generateTunnelNameWith(nil)
	if err != nil {
		t.Fatalf("second generateTunnelNameWith(nil): %v", err)
	}
	if name == name2 {
		t.Fatalf("expected unique names, got %q twice", name)
	}
}

func TestSetupTunnel_Validation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		dest    netip.Addr
		vm      netip.Addr
		wantErr string
	}{
		{"InvalidDest", netip.Addr{}, netip.MustParseAddr("10.0.0.1"), "invalid destination address:"},
		{"InvalidVM", netip.MustParseAddr("10.0.0.1"), netip.Addr{}, "invalid VM address:"},
		{"FamilyMismatch_v4v6", netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("fd00::1"), "families must match"},
		{"FamilyMismatch_v6v4", netip.MustParseAddr("fd00::1"), netip.MustParseAddr("10.0.0.1"), "families must match"},
	}

	for i, tt := range tests {
		tunnelName := fmt.Sprintf("tv%d", i)
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			defer teardownTunnel(context.Background(), tunnelName)
			err := setupTunnel(context.Background(), tt.dest, tt.vm, TunnelModeIPIP, tunnelName)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

// TestValidateTunnelAddrs_AcceptsValidPairs pins the valid side of
// validateTunnelAddrs directly. The previous valid-case coverage went
// through setupTunnel with a conditional assertion (fail only if the
// error happened to contain "invalid"/"mismatch"), so a regression that
// rejected valid pairs with differently-worded errors — or dropped the
// Unmap handling — passed green: setupTunnel then failed at `ip tunnel
// add` and the test tolerated any non-validation error. A missing
// rejection is pinned by TestSetupTunnel_Validation above and
// TestValidateTunnelAddrsRejectsZoned (zonedaddr_test.go).
func TestValidateTunnelAddrs_AcceptsValidPairs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		dest netip.Addr
		vm   netip.Addr
	}{
		{"IPv4", netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.244.1.15")},
		{"IPv6", netip.MustParseAddr("fd00::1"), netip.MustParseAddr("fd00::2")},
		{"MappedV4Unmapped", netip.MustParseAddr("::ffff:192.168.1.1").Unmap(), netip.MustParseAddr("192.168.1.2")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := validateTunnelAddrs(tc.dest, tc.vm); err != nil {
				t.Fatalf("validateTunnelAddrs(%s, %s) = %v, want nil", tc.dest, tc.vm, err)
			}
		})
	}
}

func TestSetupTunnel_WithoutRoot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		dest string
		vm   string
		mode TunnelMode
	}{
		{"IPv4_IPIP", "10.0.0.1", "10.244.1.15", TunnelModeIPIP},
		{"IPv4_GRE", "10.0.0.1", "10.244.1.15", TunnelModeGRE},
		{"IPv6_IPIP", "fd00::1", "fd00::2", TunnelModeIPIP},
		{"IPv6_GRE", "fd00::1", "fd00::2", TunnelModeGRE},
	}

	for i, tt := range tests {
		tunnelName := fmt.Sprintf("tw%d", i)
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// The valid side is pinned directly, not by sniffing
			// setupTunnel's error for substrings: the old conditional
			// (fail only if the error contained "invalid"/"mismatch")
			// passed even when validation rejected a valid pair with a
			// differently-worded message such as "must not carry a zone".
			if err := validateTunnelAddrs(netip.MustParseAddr(tt.dest), netip.MustParseAddr(tt.vm)); err != nil {
				t.Fatalf("validateTunnelAddrs(%s, %s) = %v, want nil", tt.dest, tt.vm, err)
			}
			defer teardownTunnel(context.Background(), tunnelName)
			err := setupTunnel(context.Background(),
				netip.MustParseAddr(tt.dest),
				netip.MustParseAddr(tt.vm),
				tt.mode,
				tunnelName,
			)
			// Any setupTunnel failure here must be an ip-command
			// failure, never one of validateTunnelAddrs' exact errors.
			for _, validationErr := range []string{
				"invalid destination address:",
				"invalid VM address:",
				"must not carry a zone",
				"address families must match",
			} {
				if err != nil && strings.Contains(err.Error(), validationErr) {
					t.Fatalf("should pass validation and fail at ip command, got: %v", err)
				}
			}
		})
	}
}

func TestTeardownTunnel_NoTunnel(t *testing.T) {
	t.Parallel()
	// teardownTunnel is best-effort and never panics, even with no tunnel.
	teardownTunnel(context.Background(), "test-tun")
}

func TestSetupTunnel_ContextCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	defer teardownTunnel(context.Background(), "tstcc")
	err := setupTunnel(ctx,
		netip.MustParseAddr("10.0.0.1"),
		netip.MustParseAddr("10.244.1.15"),
		TunnelModeIPIP,
		"tstcc",
	)
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
}

func TestRollbackTunnel_NoTunnel(t *testing.T) {
	t.Parallel()
	err := rollbackTunnel(context.Background(), "nonexistent-tun")
	if err == nil {
		t.Fatal("expected error for nonexistent tunnel")
	}
}
