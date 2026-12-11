// Package migcontract is the leaf contract shared by the migration engine
// (internal/migration, the in-pod source/dest binaries) and the control
// plane (internal/orchestrator, internal/controller, internal/dashboard):
// the KATAMARAN_* stdout marker strings, the Job deadline and tuning
// bounds, the well-known QMP socket paths, and the small validators both
// sides must agree on.
//
// It exists so the control plane validates a Request and scrapes source
// pod logs without importing the migration engine merely to read a
// constant — the same reason internal/adopt, internal/sandboxpersist and
// internal/migrationmeta are leaf packages. No katamaran imports here.
package migcontract

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"
)

// Structured stdout markers printed by the source binary on its pod log.
// These strings are a wire protocol between binaries; every producer and
// consumer references these constants so the exact spelling cannot drift.
const (
	// CmdlineAtMarker prefixes the captured-cmdline host path that
	// deploy/migrate.sh waits for, then copies over kubectl cp to stage
	// on the dest node.
	CmdlineAtMarker = "KATAMARAN_CMDLINE_AT="

	// CmdlineB64Marker prefixes the base64 QEMU cmdline payload that
	// replay-mode dest jobs decode to spawn their own QEMU.
	CmdlineB64Marker = "KATAMARAN_CMDLINE_B64="

	// VMConfigB64Marker / AgentConfigB64Marker prefix the base64 Kata
	// persist.json payloads scraped for factory VM adoption.
	VMConfigB64Marker    = "KATAMARAN_VMCONFIG_B64="
	AgentConfigB64Marker = "KATAMARAN_AGENTCONFIG_B64="

	// ProgressMarker, ResultMarker, DowntimeLimitMarker, and PhaseMarker are
	// space-terminated because their payloads are key=value fields appended
	// after one space; scrapers match these exact prefixes.
	ProgressMarker      = "KATAMARAN_PROGRESS "
	ResultMarker        = "KATAMARAN_RESULT "
	DowntimeLimitMarker = "KATAMARAN_DOWNTIME_LIMIT "
	PhaseMarker         = "KATAMARAN_PHASE "
)

// DefaultQMPSocket is the CLI's default --qmp value for source mode.
// RunSource treats this exact value (or empty) as "no explicit
// override" and replaces it with the sandbox-resolved socket path,
// so the katamaran CLI default must stay identical to it.
const DefaultQMPSocket = "/run/vc/vm/extra-monitor.sock"

// DestDefaultQMPSocket is the well-known placeholder socket path the
// orchestrator bakes into the dest Job when no explicit --qmp-dest is
// provided. RunDestination overrides it (and empty) with the real
// sandbox-derived path at runtime, so the rendered Job template value
// must stay identical to it.
const DestDefaultQMPSocket = "/run/vc/vm/katamaran-dest/qmp.sock"

// JobActiveDeadline is the wall-clock budget the rendered source and dest
// Jobs carry as spec.activeDeadlineSeconds, and the budget the
// controller's StatusTimeout and the dashboard's run timeout match.
// Kubernetes kills a Job the moment it elapses, so a deadline shorter than
// the phases a migration can legitimately spend aborts a healthy transfer
// (storage sync alone runs up to 2h), while a shorter controller
// StatusTimeout marks the CR Failed while its Job is still running. Both
// therefore derive from this one value, which must exceed the source
// binary's storage-sync (2h) + RAM-migration (1h) budgets with
// startup/CNI headroom.
//
// The two Job templates under internal/orchestrator/templates/ carry the
// same number as YAML (deploy/migrate.sh renders those files with
// envsubst, which cannot call into Go). TestJobDeadlineAgreesWithTemplates
// in internal/orchestrator fails if the YAML and this constant drift.
const JobActiveDeadline = 4 * time.Hour

// MigrateStatusFailed / MigrateStatusCancelled are the terminal failure
// values of QEMU's query-migrate status, as emitted in the source
// binary's KATAMARAN_PROGRESS status= field and scraped by the
// orchestrator. Declared here, not only in internal/qmp, so the control
// plane can recognize a terminal progress line without importing the QMP
// client for two string constants; internal/qmp keeps its typed
// MigrateStatus for wire decoding and must stay spelled identically.
const (
	MigrateStatusFailed    = "failed"
	MigrateStatusCancelled = "cancelled"
)

// TunnelMode specifies the encapsulation protocol for the migration IP tunnel.
// Declared here, not in internal/migration, so the control plane's
// orchestrator.Request can carry the typed enum without importing the
// engine merely to name its values — the same reason the markers above
// live in this leaf package.
type TunnelMode string

const (
	// TunnelModeIPIP uses IPIP (IPv4) or IP6IP6 (IPv6). Minimal overhead.
	TunnelModeIPIP TunnelMode = "ipip"
	// TunnelModeGRE uses GRE (IPv4) or IP6GRE (IPv6). Supported by cloud middleboxes.
	TunnelModeGRE TunnelMode = "gre"
	// TunnelModeNone skips tunnel creation.
	TunnelModeNone TunnelMode = "none"
)

// DefaultMultifdChannels is the number of parallel TCP connections used
// for RAM migration. Multifd distributes page transfer across channels,
// improving throughput when per-connection bandwidth is limited (e.g.
// nested KVM, high-latency links). Set to 0 to disable multifd.
// See MaxMultifdChannels for the accepted range.
const DefaultMultifdChannels = 4

// MaxMultifdChannels is the upper bound accepted for --multifd-channels
// at every layer. QEMU's multifd-channels migration parameter is a uint8
// (1-255 when multifd is enabled; migrate_params_check rejects anything
// outside), so a larger value would only fail inside the migration Job
// at migrate-set-parameters instead of at validation. Zero disables
// multifd and stays valid.
const MaxMultifdChannels = 255

// MaxDowntimeMS is the upper bound (in milliseconds) accepted for a
// downtime limit at every layer: the katamaran CLI's --downtime, the
// orchestrator Request validator (DowntimeMS and AutoDowntimeFloorMS),
// and the dashboard form. One constant keeps the three validators from
// drifting apart and rejecting values another layer accepts.
const MaxDowntimeMS = 60000

// DefaultDowntimeMS is the downtime limit every entry point falls back
// to when the caller supplies none: the katamaran CLI's --downtime
// default, the CRD's downtimeMS default, the dashboard's omission
// default, and RunSource's zero sentinel. One constant so no layer
// silently pauses the guest with no bound (0) while another uses 25ms —
// the same drift DefaultMultifdChannels already guards for multifd.
const DefaultDowntimeMS = 25

// MaxCNIConvergenceDelay is the upper bound accepted for the CNI
// convergence wait at every layer. It matches the CRD schema maximum
// and the orchestrator validator so a value one layer accepts is not
// rejected — or silently rendered into a Job flag that overflows
// time.ParseDuration — by another.
const MaxCNIConvergenceDelay = 600 * time.Second

// MigrationDurationBucket labels a completed migration duration for the
// Prometheus histogram both the controller and the dashboard publish.
// One implementation keeps the two binaries' bucket labels from
// drifting apart: a rung changed in one place only would split the
// same migration into different series per binary. A negative duration
// (clock step) clamps to the first bucket.
func MigrationDurationBucket(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < 30*time.Second:
		return "lt_30s"
	case d < 2*time.Minute:
		return "lt_2m"
	case d < 10*time.Minute:
		return "lt_10m"
	case d < 30*time.Minute:
		return "lt_30m"
	default:
		return "gte_30m"
	}
}

// CmdlineHostDir is the hostPath mount the source job uses to capture
// /proc/<qemu>/cmdline before emitting it to its pod log as a
// KATAMARAN_CMDLINE_B64 marker. The dest binary materializes fetched
// cmdlines under the same directory. Var (not const) so tests can point
// it at a temp dir instead of the shared hostPath.
var CmdlineHostDir = "/tmp/katamaran-cmdlines"

// IPFamily returns a human-readable label for the IP address family.
func IPFamily(addr netip.Addr) string {
	if addr.Is4() {
		return "IPv4"
	}
	return "IPv6"
}

var (
	// validIfaceName matches Linux network interface names. IFNAMSIZ is 16 (15 usable
	// chars). Allows alphanumerics, dots, hyphens, underscores, colons, and @ (VLAN).
	validIfaceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@:\-]{0,14}$`)

	// validNetnsPath matches safe network namespace paths such as /proc/<pid>/ns/net
	// or /var/run/netns/<name>. Only allows alphanumerics and common path characters.
	validNetnsPath = regexp.MustCompile(`^/[a-zA-Z0-9][a-zA-Z0-9/_.\-]*$`)

	// validDriveID matches QEMU block device IDs (e.g., "drive-virtio-disk0").
	// Only allows alphanumerics, hyphens, underscores, and dots.
	validDriveID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._\-]{0,255}$`)

	// dns1123LabelRe matches a single DNS-1123 label (used for the namespace in
	// <namespace>/<pod> references).
	dns1123LabelRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

	// dns1123SubdomainRe matches a DNS-1123 subdomain: Kubernetes pod names may
	// contain dots (e.g. StatefulSet pods, or names like "kata.demo") even
	// though namespaces are always single labels. Still injection-safe:
	// only lowercase alphanumerics, hyphens, and dots.
	dns1123SubdomainRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
)

// maxDNS1123Len is the maximum length of a DNS-1123 subdomain (Kubernetes
// namespace/object name limit).
const maxDNS1123Len = 253

// maxNetnsPathLen caps the netns path at 256 bytes. The bound is in bytes
// because the path is handed to the kernel as a byte string, and a netns
// name is a filesystem entry that can hold arbitrary bytes; the allowlist
// below then narrows it to ASCII anyway.
const maxNetnsPathLen = 256

// ValidateTapIface reports whether name is a valid Linux tap interface name.
func ValidateTapIface(name string) error {
	if !validIfaceName.MatchString(name) {
		return fmt.Errorf("invalid tap interface name: %q", name)
	}
	return nil
}

// ValidateTapNetns reports whether path is a valid network namespace path.
func ValidateTapNetns(path string) error {
	if len(path) > maxNetnsPathLen {
		return fmt.Errorf("netns path too long: %d bytes (max %d)", len(path), maxNetnsPathLen)
	}
	if strings.Contains(path, "..") {
		return fmt.Errorf("netns path contains path traversal: %q", path)
	}
	if !validNetnsPath.MatchString(path) {
		return fmt.Errorf("invalid netns path: %q", path)
	}
	return nil
}

// ValidateDriveID reports whether id is a valid QEMU block device ID.
func ValidateDriveID(id string) error {
	if !validDriveID.MatchString(id) {
		return fmt.Errorf("invalid drive ID: %q", id)
	}
	return nil
}

// ValidateDriveIDs validates each ID and rejects duplicates.
func ValidateDriveIDs(ids []string) error {
	if len(ids) == 0 {
		return fmt.Errorf("at least one drive ID is required")
	}
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if err := ValidateDriveID(id); err != nil {
			return err
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("duplicate drive ID: %q", id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

// ValidateDNSLabel reports whether s is a valid DNS-1123 label (lowercase
// alphanumerics and hyphens): the format of Kubernetes namespaces.
func ValidateDNSLabel(s string) bool {
	// NFC-normalize before matching: a pod/namespace name arriving in NFD
	// (macOS filesystem, some clients) must compare equal to its NFC
	// spelling instead of being two distinct identities. DNS-1123 names
	// are ASCII, so this only matters to reject non-ASCII homoglyphs /
	// combining marks that would otherwise slip past a byte check on a
	// filesystem that folds them. Pure-ASCII input is already NFC, so
	// skip the normalizer's per-call scan/allocation on the common path.
	if !isASCII(s) {
		s = norm.NFC.String(s)
	}
	return len(s) > 0 && len(s) <= maxDNS1123Len && dns1123LabelRe.MatchString(s)
}

// ValidateDNSSubdomain reports whether s is a valid DNS-1123 subdomain
// (dot-separated labels): the format of Kubernetes pod names.
func ValidateDNSSubdomain(s string) bool {
	if !isASCII(s) {
		s = norm.NFC.String(s)
	}
	return len(s) > 0 && len(s) <= maxDNS1123Len && dns1123SubdomainRe.MatchString(s)
}

// isASCII reports whether s contains only ASCII bytes. ASCII is a subset
// of NFC-stable text, so normalizers can skip it without changing output.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
