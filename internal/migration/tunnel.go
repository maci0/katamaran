package migration

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"

	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/migcontract"
)

// TunnelMode specifies the encapsulation protocol for the migration IP tunnel.
type TunnelMode = migcontract.TunnelMode

const (
	// tunnelPrefix is the prefix for the IP tunnel interface name created
	// during migration to forward in-flight traffic from source to destination.
	// Each migration generates a unique suffix to support parallel migrations.
	tunnelPrefix = "mig-"

	// TunnelModeIPIP uses IPIP (IPv4) or IP6IP6 (IPv6). Minimal overhead.
	TunnelModeIPIP TunnelMode = migcontract.TunnelModeIPIP
	// TunnelModeGRE uses GRE (IPv4) or IP6GRE (IPv6). Supported by cloud middleboxes.
	TunnelModeGRE TunnelMode = migcontract.TunnelModeGRE
	// TunnelModeNone skips tunnel creation.
	TunnelModeNone TunnelMode = migcontract.TunnelModeNone
)

// tunnelNameFromBytes renders entropy bytes as a tunnel interface name:
// tunnelPrefix plus a hex suffix. The result is 14 characters for 5 bytes,
// within the Linux IFNAMSIZ limit (15 chars + null terminator).
func tunnelNameFromBytes(b []byte) string {
	return tunnelPrefix + hex.EncodeToString(b)
}

// tunnelNameSource mints tunnel interface names. Production uses
// crypto/rand (a tunnel name is a host-visible interface that must not
// collide across concurrent migrations). crypto/rand is the one input
// synctest cannot virtualize, so a deterministic run substitutes a
// scripted source via generateTunnelNameWith and the same source script
// creates the same interface name, byte for byte. Same seam shape as
// orchestrator.native.ids.
type tunnelNameSource func() (string, error)

func randomTunnelName() (string, error) {
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating tunnel name: %w", err)
	}
	return tunnelNameFromBytes(b[:]), nil
}

func generateTunnelNameWith(src tunnelNameSource) (string, error) {
	if src != nil {
		return src()
	}
	return randomTunnelName()
}

// validateTunnelAddrs checks that both endpoints are valid addresses of the
// same family. RunSource and setupTunnel both need this, and the two must
// agree: the source validates before migrating, the tunnel again before
// touching the host stack.
func validateTunnelAddrs(dest, vm netip.Addr) error {
	if !dest.IsValid() {
		return fmt.Errorf("invalid destination address: %s", dest)
	}
	if !vm.IsValid() {
		return fmt.Errorf("invalid VM address: %s", vm)
	}
	// A zone names a host-local interface on this machine; the remote
	// endpoint and the QEMU tcp:/nbd: URIs cannot honor it, and
	// Addr.String() would embed "%eth0" into tunnel/route commands and
	// URIs that then fail deep in the Job. Reject at startup instead.
	if dest.Zone() != "" {
		return fmt.Errorf("destination address must not carry a zone: %s", dest)
	}
	if vm.Zone() != "" {
		return fmt.Errorf("VM address must not carry a zone: %s", vm)
	}
	if dest.Is4() != vm.Is4() {
		return fmt.Errorf("destination (%s) and VM (%s) address families must match", dest, vm)
	}
	return nil
}

// setupTunnel creates an IP tunnel to the destination node and installs
// a host route for the VM IP through it. This ensures packets arriving at the
// (now-stale) source during CNI convergence are forwarded to the destination.
//
// Both addresses must be the same family and already Unmap'd by the caller.
//
// The function is idempotent: any pre-existing tunnel with the same name is
// removed before creation to handle restarts or repeated invocations cleanly.
//
// On partial failure (e.g., route add fails after tunnel is created), the
// tunnel is cleaned up before returning the error to prevent resource leaks.
func setupTunnel(ctx context.Context, dest, vm netip.Addr, tunnelMode TunnelMode, tunnelName string) error {
	tunnelStart := migrationNow()
	if err := validateTunnelAddrs(dest, vm); err != nil {
		return err
	}

	destStr := dest.String()
	vmStr := vm.String()

	// Remove any stale tunnel from a previous run. Errors are expected
	// (tunnel typically doesn't exist on first run) and silently ignored.
	// If there is a real problem (e.g., EPERM), it will surface when we
	// attempt to create the new tunnel below.
	cctx, ccancel := cleanupCtx(ctx)
	defer ccancel()
	if err := runCmd(cctx, "ip", "link", "del", tunnelName); err == nil {
		slog.Info("Removed stale tunnel from previous run", "tunnel", tunnelName)
	}

	// Create tunnel with the selected encapsulation mode.
	// ipip: ipip (v4) / ip6ip6 (v6): minimal overhead, may be blocked by cloud VPCs.
	// gre:  gre  (v4) / ip6gre  (v6): +4 bytes overhead, widely supported by middleboxes.
	var mode string
	switch {
	case tunnelMode == TunnelModeGRE && dest.Is6():
		mode = "ip6gre"
	case tunnelMode == TunnelModeGRE:
		mode = string(TunnelModeGRE)
	case dest.Is6():
		mode = "ip6ip6"
	default:
		mode = string(TunnelModeIPIP)
	}

	slog.Debug("Selected tunnel encapsulation", "mode", mode, "tunnel", tunnelName, "dest", destStr, "vm", vmStr)

	var err error
	if dest.Is6() {
		err = runCmd(ctx, "ip", "-6", "tunnel", "add", tunnelName,
			"mode", mode, "remote", destStr, "local", "::")
	} else {
		err = runCmd(ctx, "ip", "tunnel", "add", tunnelName,
			"mode", mode, "remote", destStr, "local", "any")
	}
	if err != nil {
		return fmt.Errorf("creating tunnel: %w", err)
	}

	if err := runCmd(ctx, "ip", "link", "set", tunnelName, "up"); err != nil {
		return errors.Join(fmt.Errorf("bringing up tunnel: %w", err), rollbackTunnel(ctx, tunnelName))
	}

	// Use "replace" instead of "add" for idempotency: the VM IP may already
	// have a route via the local pod network on the source node.
	if vm.Is6() {
		err = runCmd(ctx, "ip", "-6", "route", "replace", vmStr, "dev", tunnelName)
	} else {
		err = runCmd(ctx, "ip", "route", "replace", vmStr, "dev", tunnelName)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("adding route for %s through tunnel: %w", vmStr, err), rollbackTunnel(ctx, tunnelName))
	}
	slog.Info("Tunnel setup complete", "tunnel", tunnelName, "mode", mode, "dest", destStr, "vm", vmStr, "duration_ms", logging.DurationMS(migrationNow().Sub(tunnelStart)))
	return nil
}

// rollbackTunnel deletes the tunnel interface on partial setup failure.
// Returns the error (if any) for callers to combine with errors.Join.
func rollbackTunnel(ctx context.Context, tunnelName string) error {
	cctx, ccancel := cleanupCtx(ctx)
	defer ccancel()
	err := runCmd(cctx, "ip", "link", "del", tunnelName)
	if err != nil {
		slog.Warn("Failed to clean up tunnel", "tunnel", tunnelName, "error", err)
	}
	return err
}

// teardownTunnel removes the IP tunnel created during migration.
// Uses "ip link del" which works for all tunnel types (ipip, ip6ip6, gre, ip6gre).
// Deleting the tunnel implicitly removes the associated host route.
//
// Best-effort: all errors are logged as warnings but otherwise ignored,
// since this runs during cleanup where the tunnel may already be gone.
func teardownTunnel(ctx context.Context, tunnelName string) {
	if err := runCmd(ctx, "ip", "link", "del", tunnelName); err != nil {
		slog.Warn("Tunnel teardown failed", "tunnel", tunnelName, "error", err)
	}
}
