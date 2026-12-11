package dashboard

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// maxTargetLen caps target length to the maximum DNS hostname length (253).
const maxTargetLen = 253

// targetDNSTimeout bounds the DNS resolution performed during target
// validation. Without an explicit timeout, a slow or unreachable resolver
// can stall the HTTP handler beyond the server's request timeouts.
const targetDNSTimeout = 5 * time.Second

var errUnsafeTargetIP = errors.New("target resolves to a blocked IP address")

// fullwidthColon is U+FF1A FULLWIDTH COLON. An operator pasting a target
// from a CJK IME (or a fullwidth-formatting document) produces it in
// place of ASCII ':'; it is not a port separator to SplitHostPort, so
// the target is rejected as a malformed hostname. Folding it to ':' at
// ingestion makes the pasted form validate like the ASCII form typed.
// The fold is colon-only: other fullwidth characters (e.g. fullwidth
// letters in the host) stay rejected, matching the ASCII-only host
// grammar safeTargetIPs enforces downstream.
const fullwidthColon = "\uff1a"

// foldFullwidthColon maps U+FF1A to ASCII ':' for target ingestion.
// ASCII input is returned unchanged (no allocation).
func foldFullwidthColon(s string) string {
	if !strings.Contains(s, fullwidthColon) {
		return s
	}
	return strings.ReplaceAll(s, fullwidthColon, ":")
}

func splitTarget(target string) (host, port string, hasPort bool, ok bool) {
	if h, p, err := net.SplitHostPort(target); err == nil {
		return h, p, true, true
	}
	if strings.HasPrefix(target, "[") && strings.HasSuffix(target, "]") {
		host = target[1 : len(target)-1]
		return host, "", false, host != ""
	}
	return target, "", false, true
}

// validTargetPort accepts a decimal port in 1-65535. ParseUint rejects any
// non-digit and any sign prefix, and bitSize 16 is the 65535 ceiling.
func validTargetPort(port string) bool {
	p, err := strconv.ParseUint(port, 10, 16)
	return err == nil && p >= 1
}

// blockedMetadataIPs are well-known cloud-provider instance metadata
// endpoints. AWS/GCP/Azure share 169.254.169.254 (already covered by the
// link-local check on most platforms but pinned here defensively); AWS IMDS
// also exposes an IPv6 alias; Alibaba Cloud uses 100.100.100.200 (carrier
// CGNAT range, not link-local). Accessing these from the dashboard pod
// could disclose node IAM credentials, so we hard-block them.
var blockedMetadataIPs = []net.IP{
	net.ParseIP("169.254.169.254"),
	net.ParseIP("fd00:ec2::254"),
	net.ParseIP("100.100.100.200"),
	// GCP metadata also answers on the hostname form's well-known IP and
	// on fd00:ec2::254 already above; Azure/GCP link-local IPs are covered
	// by IsLinkLocalUnicast, but the CGNAT metadata range is pinned via
	// blockedTargetCIDRs below.
}

// blockedTargetCIDRs covers ranges SSRF screening must reject that
// net.IP's IsLoopback/IsLinkLocal do not: RFC 6598 CGNAT 100.64.0.0/10
// (Alibaba metadata at 100.100.100.200 lives here), 0.0.0.0/8 "this host
// on this network" (IsUnspecified matches only 0.0.0.0 itself, but a
// connect() to any 0.x.x.x routes to loopback on Linux, so 0.0.0.1 would
// otherwise reach the same services as 127.0.0.1), and both NAT64
// prefixes (64:ff9b:1::/48 local-use and the RFC 6052 well-known
// 64:ff9b::/96; each embeds an IPv4 in its low 32 bits an attacker can
// point at metadata, e.g. 64:ff9b::a9fe:a9fe for 169.254.169.254).
// RFC1918/ULA targets remain allowed: the loadgen's purpose is pinging
// cluster-internal dest IPs, and the endpoint is documented as reachable
// only from the pod network / port-forward (THREAT_MODEL T3 records the
// residual risk; blocking private space would break the feature without
// closing unauthenticated access to the migrate API itself).
var blockedTargetCIDRs = []string{
	"0.0.0.0/8",      // "this host on this network" (routes to loopback)
	"100.64.0.0/10",  // CGNAT (RFC6598); Alibaba metadata lives here
	"64:ff9b::/96",   // well-known NAT64 (embeds IPv4 in low 32 bits)
	"64:ff9b:1::/48", // local-use NAT64 (embeds private IPv4)
}

var blockedTargetNets []*net.IPNet

func init() {
	for _, c := range blockedTargetCIDRs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic("dashboard: bad blocked CIDR " + c)
		}
		blockedTargetNets = append(blockedTargetNets, n)
	}
}

func blockedTargetIP(ip net.IP) bool {
	if len(ip) == 0 {
		return true
	}
	// Normalize IPv4-in-IPv6 so ::ffff:127.0.0.1 cannot bypass the v4
	// checks (IsLoopback handles mapped already in modern Go, but the
	// CIDR.Contains below uses the 16-byte form; Unmap first).
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() ||
		ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() {
		return true
	}
	for _, blocked := range blockedMetadataIPs {
		b := blocked
		if v4 := b.To4(); v4 != nil {
			b = v4
		}
		if ip.Equal(b) {
			return true
		}
	}
	for _, n := range blockedTargetNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func lookupSafeTargetIPs(ctx context.Context, host string) ([]net.IP, error) {
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, errUnsafeTargetIP
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		if blockedTargetIP(addr.IP) {
			return nil, errUnsafeTargetIP
		}
		ips = append(ips, addr.IP)
	}
	return ips, nil
}

// safeTargetIPs runs every static and SSRF check on the target and
// additionally resolves the host, returning the screened IPs so callers
// can pin the target to the exact address that was validated instead of
// paying for (and racing) a second lookup. ok=true guarantees ips is
// non-empty (lookupSafeTargetIPs errors on an empty resolution), so
// callers may index ips[0]. ok=false means the target must be
// rejected: unresolvable hostnames fail closed here to prevent SSRF bypass
// via names that the Go resolver cannot resolve but the target process
// (ping, HTTP client) might resolve differently.
//
// ctx bounds the DNS lookup only; it is the caller's request context so a
// client that disconnects mid-lookup cancels the resolver query.
func safeTargetIPs(ctx context.Context, target string) ([]net.IP, bool) {
	if len(target) > maxTargetLen+len(":65535") {
		return nil, false
	}
	if strings.HasPrefix(target, "-") {
		return nil, false
	}
	// Reject path separators: valid targets are host or host:port only.
	// Without this, "service:8080/admin/action" would be constructed into
	// "http://service:8080/admin/action", enabling path-controlled SSRF.
	if strings.Contains(target, "/") {
		return nil, false
	}
	host, port, hasPort, ok := splitTarget(target)
	if !ok || host == "" || len(host) > maxTargetLen {
		return nil, false
	}
	if hasPort && !validTargetPort(port) {
		return nil, false
	}
	// Reject shell metacharacters and null bytes that could escape into
	// arguments. Null bytes are rejected explicitly because C-based system
	// calls (ping, DNS resolver with cgo) truncate at \x00, which could
	// cause the validated hostname to differ from what the subprocess sees.
	if strings.ContainsAny(host, "\x00;|&$`\\\"'<>(){}!\n\r\t @#%") {
		return nil, false
	}
	// Reject ".." sequences in the host: prevents abuse of resolver quirks
	// or downstream URL-construction edge cases where ".." could traverse
	// or confuse host parsing.
	if strings.Contains(host, "..") {
		return nil, false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, targetDNSTimeout)
	defer cancel()
	ips, err := lookupSafeTargetIPs(lookupCtx, host)
	if err == nil && len(ips) == 0 {
		err = errUnsafeTargetIP
	}
	if err != nil {
		// Distinguish "DNS is broken" from "target blocked" in the logs:
		// both fail closed identically, but an operator chasing a
		// legitimate target that stopped resolving needs the underlying
		// resolver/policy error to tell the cases apart.
		slog.Warn("Target rejected by safe-IP screen", "target", target, "reason", err, "request_id", requestIDFromContext(ctx))
		return nil, false
	}
	return ips, true
}

// validFormValue wraps orchestrator.ValidateSafeArgValue to check that a form
// value contains only shell-safe characters and does not exceed max len.
func validFormValue(v string) bool {
	return orchestrator.ValidateSafeArgValue("form field", v) == nil
}

// stripBOM removes a single leading U+FEFF (UTF-8 BOM) from a form value.
// Browsers/editors saving UTF-8 with BOM prepend it; ValidateSafeArgValue
// then rejects the field though the visible value is valid ASCII, and Go
// TrimSpace does not treat U+FEFF as space (JS trim does), so UI and
// server disagreed. Strip at ingestion to keep them in agreement.
func stripBOM(v string) string {
	return strings.TrimPrefix(v, "\ufeff")
}
