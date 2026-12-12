package orchestrator

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/maci0/katamaran/internal/migcontract"

	"golang.org/x/text/unicode/norm"
)

// maxPodWaitTimeoutSeconds caps spec.podWaitTimeoutSeconds. Matches the CRD
// schema's maximum (config/crd/migration.yaml) so the two validators cannot
// disagree: a value the apiserver accepts must not be rejected here, and a
// value it rejects must not be accepted. See the comment on the
// PodWaitTimeoutSeconds check in Validate for why an upper bound is required.
const maxPodWaitTimeoutSeconds = 3600

// MaxPodWaitTimeout is the documented pod-wait bound shared by every config
// source: CR field, --pod-wait-timeout flag, and KATAMARAN_POD_WAIT_TIMEOUT.
// Exported so cmd/katamaran-mgr can validate its flag/env values against the
// same cap Validate enforces for CRs, instead of accepting an unbounded
// duration the CR surface would reject.
const MaxPodWaitTimeout = maxPodWaitTimeoutSeconds * time.Second

// maxCNIConvergenceDelaySeconds caps spec.cniConvergenceDelaySeconds. Matches
// the CRD schema's maximum so the two validators cannot disagree; see the
// comment on the CNIConvergenceDelaySeconds check in Validate for why an upper
// bound is required.
const maxCNIConvergenceDelaySeconds = 600

// validTunnelMode, validLogLevel, and validLogFormat are the one definition
// of each enum. Validate (full request) and validateRequestShellArgs
// (Resume path, which skips Validate) both gate on them: two copies with
// string literals on one side drifted already (typed migcontract constants
// vs "ipip"/"gre"/"none" literals), so a renamed tunnel mode would be
// accepted by one path and rejected by the other.
func validTunnelMode(m migcontract.TunnelMode) bool {
	return m == "" || m == migcontract.TunnelModeIPIP || m == migcontract.TunnelModeGRE || m == migcontract.TunnelModeNone
}

func validLogLevel(level string) bool {
	switch level {
	case "", "debug", "info", "warn", "warning", "error":
		return true
	}
	return false
}

func validLogFormat(format string) bool {
	return format == "" || format == "text" || format == "json"
}

// SameNode reports whether source and dest name the same node under NFC
// equality: an NFD spelling of a node name (e.g. from a macOS client or a
// manual dashboard entry) must match its NFC form from the apiserver, or
// a same-node migration slips past the byte-equality checks and corrupts
// the VM. This is the one definition every same-node guard shares.
func SameNode(source, dest string) bool {
	return norm.NFC.String(source) == norm.NFC.String(dest)
}

// samePod reports whether two pod refs name the same pod under NFC equality
// in both namespace and name, mirroring SameNode.
func samePod(a, b *PodRef) bool {
	if a == nil || b == nil {
		return false
	}
	return norm.NFC.String(a.Namespace) == norm.NFC.String(b.Namespace) &&
		norm.NFC.String(a.Name) == norm.NFC.String(b.Name)
}

// Validate checks a Request for required fields and mode consistency. Exposed
// so callers (e.g. the dashboard's HTTP handler) can pre-validate before
// calling Apply.
func Validate(req Request) error {
	if req.SourceNode == "" {
		return errors.New("sourceNode is required")
	}
	// DestNode may be empty when SourcePod is set (auto-selection mode).
	// In that case DestIP is also deferred until the dest Job is scheduled.
	if req.DestNode == "" && req.SourcePod == nil {
		return errors.New("destNode is required when sourcePod is not set")
	}
	if req.DestNode != "" && SameNode(req.SourceNode, req.DestNode) {
		return errors.New("sourceNode and destNode must differ")
	}
	if req.DestNode != "" && req.DestIP == "" {
		return errors.New("destIP is required")
	}
	if !utf8.ValidString(req.SourceNode) || !utf8.ValidString(req.DestNode) || !utf8.ValidString(req.Image) {
		return errors.New("sourceNode, destNode and image must be valid UTF-8")
	}
	if req.Image == "" {
		return errors.New("image is required")
	}
	if req.SourcePod == nil {
		// Legacy mode: SourceQMP + VMIP required.
		if req.SourceQMP == "" || req.VMIP == "" {
			return errors.New("either SourcePod or (SourceQMP + VMIP) is required")
		}
	} else if req.SourcePod.Name == "" || req.SourcePod.Namespace == "" {
		return errors.New("sourcePod requires both Name and Namespace")
	}
	// ReplayCmdline and auto-select (empty DestNode) are mutually exclusive.
	// Replay requires the source Job to start first so it can emit the QEMU
	// cmdline marker; auto-select requires the dest Job to start first so its
	// scheduled node can be resolved into DestIP before the source Job is
	// rendered. Apply cannot satisfy both orderings, so the replay branch
	// would render the source Job with an empty DestIP and the migration would
	// never connect. Reject the combination instead of silently building a
	// broken source Job.
	if req.ReplayCmdline && req.DestNode == "" {
		return errors.New("replayCmdline requires destNode to be set (it is incompatible with destination auto-selection)")
	}
	// ReplayCmdline needs the source QEMU's pid to read /proc/<pid>/cmdline,
	// and only the pod resolver can produce one: RunSource fails outright with
	// "--emit-cmdline-to requires pod-mode" when SourcePod is unset, and
	// Apply injects --emit-cmdline-to into the source Job for every replay
	// request. Legacy SourceQMP+VMIP requests would therefore create a source
	// Job that always dies. deploy/migrate.sh rejects the combination up
	// front and the CRD path always sets SourcePod, so this closes the one
	// remaining entry point instead of letting the Job fail at runtime.
	if req.ReplayCmdline && req.SourcePod == nil {
		return errors.New("replayCmdline requires sourcePod to be set (the source QEMU pid is resolved from the pod)")
	}
	if req.DestPod != nil && (req.DestPod.Name == "" || req.DestPod.Namespace == "") {
		return errors.New("destPod requires both Name and Namespace")
	}
	if samePod(req.SourcePod, req.DestPod) {
		return errors.New("sourcePod and destPod must differ")
	}
	// Enum checks are case-sensitive and accept only the canonical
	// lowercase values rendered into Job args. The katamaran CLI normalizes
	// enum flag case before validating, so this is deliberately stricter
	// than the runtime requires: case variants are rejected at request time
	// instead of being silently accepted in a running migration Job.
	if !validTunnelMode(req.TunnelMode) {
		return fmt.Errorf("tunnelMode must be one of ipip, gre, or none, got %q", req.TunnelMode)
	}
	if req.DowntimeMS < 0 || req.DowntimeMS > migcontract.MaxDowntimeMS {
		return fmt.Errorf("downtimeMS must be between 0 and %d, got %d", migcontract.MaxDowntimeMS, req.DowntimeMS)
	}
	// MultifdChannels above QEMU's uint8 limit would be rejected by
	// migrate-set-parameters inside the Job (see
	// migcontract.MaxMultifdChannels); longer captures a matching CRD
	// maximum. Reject here so no entry point submits a Job that can
	// only fail at runtime.
	if req.MultifdChannels < 0 || req.MultifdChannels > migcontract.MaxMultifdChannels {
		return fmt.Errorf("multifdChannels must be between 0 and %d, got %d", migcontract.MaxMultifdChannels, req.MultifdChannels)
	}
	// AutoDowntimeFloorMS is the lower bound for the auto-calculated downtime
	// and becomes the programmed downtime directly when the RTT is ~0, so it is
	// the same unit and budget as DowntimeMS and shares its upper bound. A floor
	// above MaxDowntimeMS would pause the guest longer than the fixed-downtime
	// path ever allows, defeating the tool's purpose.
	if req.AutoDowntimeFloorMS < 0 || req.AutoDowntimeFloorMS > migcontract.MaxDowntimeMS {
		return fmt.Errorf("autoDowntimeFloorMS must be between 0 and %d, got %d", migcontract.MaxDowntimeMS, req.AutoDowntimeFloorMS)
	}
	// CNIConvergenceDelaySeconds is rendered into the source Job as
	// --cni-convergence-delay <N>s, which the katamaran CLI parses with
	// time.ParseDuration. A value past 9223372036 overflows int64
	// nanoseconds, so the flag fails to parse and the source Job dies on
	// startup with a parse error instead of the request being rejected here.
	// The Job is already submitted by this point, so the failure surfaces as
	// a crashed migration rather than a rejected request. 10 minutes is far
	// beyond any real CNI convergence window and matches the CRD maximum.
	if req.CNIConvergenceDelaySeconds < 0 || req.CNIConvergenceDelaySeconds > maxCNIConvergenceDelaySeconds {
		return fmt.Errorf("cniConvergenceDelaySeconds must be between 0 and %d, got %d", maxCNIConvergenceDelaySeconds, req.CNIConvergenceDelaySeconds)
	}
	if !validLogLevel(req.LogLevel) {
		return fmt.Errorf("logLevel must be one of debug, info, warn, warning, or error, got %q", req.LogLevel)
	}
	if !validLogFormat(req.LogFormat) {
		return fmt.Errorf("logFormat must be one of text or json, got %q", req.LogFormat)
	}
	// PodWaitTimeoutSeconds is multiplied by time.Second when building the
	// pod-wait deadline (waitForJobPod). That product overflows int64
	// nanoseconds above ~9.2e9 seconds and wraps negative, making the wait
	// context expire instantly instead of honoring the requested timeout.
	// The cap is the CRD schema's maximum, 3600s: an hour is already far
	// beyond any legitimate pod start (the orchestrator default is 60s) and
	// keeps the multiplication far from overflow. A larger value is rejected
	// here exactly as the apiserver rejects it, so a Migration the schema
	// refuses cannot be submitted through a caller that bypasses admission.
	if req.PodWaitTimeoutSeconds < 0 || req.PodWaitTimeoutSeconds > maxPodWaitTimeoutSeconds {
		return fmt.Errorf("podWaitTimeoutSeconds must be between 0 and %d, got %d", maxPodWaitTimeoutSeconds, req.PodWaitTimeoutSeconds)
	}
	if req.SourceCleanup != "" && req.SourceCleanup != SourceCleanupNone && req.SourceCleanup != SourceCleanupDelete && req.SourceCleanup != SourceCleanupOrphan {
		return fmt.Errorf("sourceCleanup must be one of none, delete, or orphan, got %q", req.SourceCleanup)
	}
	if err := validateRequestShellArgs(req); err != nil {
		return err
	}
	return nil
}

// validateRequestShellArgs re-checks every field that renderSourceJob /
// renderDestJob interpolate into a Job's /bin/sh -c command. Validate runs
// it on the full request; Resume runs it alone because its CR-rebuilt
// Request legitimately lacks the dispatch-derived fields (SourceNode,
// DestIP) that the full Validate demands, but the shell command it renders
// is built from the same untrusted CR fields — the CRD schema is a
// defense-in-depth layer, not the only gate on a privileged Job.
func validateRequestShellArgs(req Request) error {
	if !validTunnelMode(req.TunnelMode) {
		return fmt.Errorf("tunnelMode must be one of ipip, gre, or none, got %q", req.TunnelMode)
	}
	if !validLogLevel(req.LogLevel) {
		return fmt.Errorf("logLevel must be one of debug, info, warn, warning, or error, got %q", req.LogLevel)
	}
	if !validLogFormat(req.LogFormat) {
		return fmt.Errorf("logFormat must be one of text or json, got %q", req.LogFormat)
	}
	if err := validateRequestArgValues(req); err != nil {
		return err
	}
	// Defense-in-depth: DestIP and VMIP are interpolated into the rendered
	// source/dest Job's shell command. Reject anything that isn't a parseable
	// IP at the orchestrator boundary so a future change to ValidateSafeArgValue
	// (or a non-dashboard caller) can't pass a value that looks IP-shaped but
	// hides shell metacharacters or hostname-style content.
	var destIP, vmIP netip.Addr
	var err error
	if req.DestIP != "" {
		destIP, err = netip.ParseAddr(req.DestIP)
		if err != nil {
			return fmt.Errorf("destIP %q is not a valid IP address: %w", req.DestIP, err)
		}
		destIP = destIP.Unmap()
		if destIP.Zone() != "" {
			return fmt.Errorf("destIP %q must not carry a zone", req.DestIP)
		}
	}
	if req.VMIP != "" {
		vmIP, err = netip.ParseAddr(req.VMIP)
		if err != nil {
			return fmt.Errorf("vmIP %q is not a valid IP address: %w", req.VMIP, err)
		}
		vmIP = vmIP.Unmap()
		if vmIP.Zone() != "" {
			return fmt.Errorf("vmIP %q must not carry a zone", req.VMIP)
		}
	}
	// The katamaran CLI and the tunnel setup both require DestIP and VMIP
	// to share an address family; a mixed pair would only fail inside the
	// source Job after it was submitted. Reject it here, where the caller
	// still gets a usage error. Both addresses are Unmap'd first so an
	// IPv4-mapped IPv6 dest (::ffff:10.0.0.2) matches an IPv4 VM, exactly
	// as the CLI treats them.
	if destIP.IsValid() && vmIP.IsValid() && destIP.Is4() != vmIP.Is4() {
		return fmt.Errorf("destIP and vmIP address family mismatch (%s vs %s)", migcontract.IPFamily(destIP), migcontract.IPFamily(vmIP))
	}
	// Tap values are rendered verbatim into the dest Job's --tap /
	// --tap-netns flags, whose CLI validates them with the same rules.
	// Reuse those validators so a request the dest binary would reject
	// at startup fails validation instead.
	if req.TapIface != "" {
		if err := migcontract.ValidateTapIface(req.TapIface); err != nil {
			return fmt.Errorf("tapIface: %w", err)
		}
	}
	if req.TapNetns != "" {
		if err := migcontract.ValidateTapNetns(req.TapNetns); err != nil {
			return fmt.Errorf("tapNetns: %w", err)
		}
	}
	return nil
}

// MaxSafeArgValueLen caps argument length in bytes to prevent buffer
// bloat. Bytes, not runes: the cap guards the rendered Job spec size, and
// accepted values are ASCII-only (see ValidateSafeArgValue), so for every
// value that can pass the byte count and the character count coincide; a
// non-ASCII value over the byte cap reports the byte overrun instead of
// masquerading as a character-count failure.
const MaxSafeArgValueLen = 512

func validateRequestArgValues(req Request) error {
	type requestArgValue struct {
		name  string
		value string
	}
	fields := []requestArgValue{
		{"SourceNode", req.SourceNode},
		{"DestNode", req.DestNode},
		{"SourceQMP", req.SourceQMP},
		{"VMIP", req.VMIP},
		{"DestQMP", req.DestQMP},
		{"DestIP", req.DestIP},
		{"Image", req.Image},
		{"TunnelMode", string(req.TunnelMode)},
		{"TapIface", req.TapIface},
		{"TapNetns", req.TapNetns},
		{"LogLevel", req.LogLevel},
		{"LogFormat", req.LogFormat},
	}
	if req.SourcePod != nil {
		fields = append(fields,
			requestArgValue{"SourcePod.Namespace", req.SourcePod.Namespace},
			requestArgValue{"SourcePod.Name", req.SourcePod.Name},
		)
	}
	if req.DestPod != nil {
		fields = append(fields,
			requestArgValue{"DestPod.Namespace", req.DestPod.Namespace},
			requestArgValue{"DestPod.Name", req.DestPod.Name},
		)
	}
	for _, f := range fields {
		if err := ValidateSafeArgValue(f.name, f.value); err != nil {
			return err
		}
	}
	return nil
}

// ValidateSafeArgValue checks that a string is safe to be passed as an argument
// to the katamaran CLI. It rejects overly long strings, path traversal, and
// characters with shell meaning. Exposed so the dashboard can validate raw
// form inputs before building a Request.
func ValidateSafeArgValue(field, value string) error {
	if value == "" {
		return nil
	}
	if len(value) > MaxSafeArgValueLen {
		return fmt.Errorf("%s is too long (%d bytes, max %d)", field, len(value), MaxSafeArgValueLen)
	}
	if strings.Contains(value, "..") {
		return fmt.Errorf("%s contains invalid path traversal", field)
	}
	// A leading '-' turns the value into a new CLI flag at every
	// "--flag <value>" rendering site (option injection): a value of
	// "--emit-cmdline-to=/etc/passwd" would otherwise reach the Job's
	// katamaran binary as a flag, not a value. No legitimate
	// node/pod/image/IP/path value starts with '-'.
	if strings.HasPrefix(value, "-") {
		return fmt.Errorf("%s must not start with '-'", field)
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '_' || r == '.' || r == '/' || r == ':' || r == '@' || r == '=' || r == '-':
		default:
			return fmt.Errorf("%s contains invalid characters", field)
		}
	}
	return nil
}
