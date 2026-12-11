package migration

import (
	"errors"
	"fmt"
	"strings"

	"github.com/maci0/katamaran/internal/adopt"
	"github.com/maci0/katamaran/internal/migcontract"
)

// ErrInvalidConfig marks a configuration value the caller got wrong, as
// opposed to a failure that happened while running with a valid
// configuration. The CLI matches on it to keep exit code 2 (argument error)
// apart from exit code 1 (migration failed).
var ErrInvalidConfig = errors.New("invalid configuration")

// ValidateSourceConfig checks the source-mode values a caller supplies,
// before any side effect. The tunnel addresses are not checked here: in pod
// mode the VM address comes from the apiserver at run time, so RunSource
// validates it once resolved.
func ValidateSourceConfig(cfg SourceConfig) error {
	if err := validateMultifdChannels(cfg.MultifdChannels); err != nil {
		return err
	}
	// DowntimeLimitMS is programmed into QEMU verbatim (or used as the
	// auto-downtime fallback). Zero is the unset sentinel used by direct
	// library callers that never set it; RunSource then programs 0ms,
	// pausing the guest with no bound. Reject negative and over-cap
	// values here, at the shared validator, so every caller (CLI,
	// RunSource) fails fast instead of only the CLI's duplicate check.
	// Zero stays valid for the existing library/test callers that rely
	// on the fallback path; the CLI keeps its stricter 1..Max check
	// for an explicitly supplied --downtime. Same ranges the CLI enforces
	// before constructing SourceConfig (cli.go --downtime /
	// --auto-downtime-floor-ms / --cni-convergence-delay) and
	// orchestrator.Validate enforces on Request. Re-checking here keeps
	// a direct RunSource caller from programming an out-of-range downtime
	// limit into QEMU or a negative floor/delay into the auto-calc.
	if cfg.DowntimeLimitMS < 0 || cfg.DowntimeLimitMS > migcontract.MaxDowntimeMS {
		return fmt.Errorf("%w: --downtime must be between 0 and %d, got %d", ErrInvalidConfig, migcontract.MaxDowntimeMS, cfg.DowntimeLimitMS)
	}
	if cfg.AutoDowntimeFloorMS < 0 || cfg.AutoDowntimeFloorMS > migcontract.MaxDowntimeMS {
		return fmt.Errorf("%w: --auto-downtime-floor-ms must be between 0 and %d, got %d", ErrInvalidConfig, migcontract.MaxDowntimeMS, cfg.AutoDowntimeFloorMS)
	}
	if cfg.CNIConvergenceDelay < 0 || cfg.CNIConvergenceDelay > migcontract.MaxCNIConvergenceDelay {
		return fmt.Errorf("%w: --cni-convergence-delay must be between 0 and %s, got %s", ErrInvalidConfig, migcontract.MaxCNIConvergenceDelay, cfg.CNIConvergenceDelay)
	}
	if err := validateQMPSocket(cfg.QMPSocket); err != nil {
		return err
	}
	if cfg.EmitCmdlineTo != "" {
		if err := validateConfigPath("--emit-cmdline-to", cfg.EmitCmdlineTo); err != nil {
			return err
		}
	}
	if cfg.EmitCmdlineTo != "" && cfg.PodName == "" {
		return fmt.Errorf("%w: --emit-cmdline-to requires pod mode (--pod-name) so the QEMU PID can be resolved", ErrInvalidConfig)
	}
	if err := validateDrives(cfg.DriveIDs, cfg.SharedStorage); err != nil {
		return err
	}
	return validateTunnelMode(cfg.TunnelMode)
}

// ValidateDestConfig checks the dest-mode values a caller supplies, before
// any side effect.
func ValidateDestConfig(cfg DestConfig) error {
	if err := validateMultifdChannels(cfg.MultifdChannels); err != nil {
		return err
	}
	if err := validateQMPSocket(cfg.QMPSocket); err != nil {
		return err
	}
	if cfg.ReplayCmdlineFile != "" {
		if err := validateConfigPath("--replay-cmdline", cfg.ReplayCmdlineFile); err != nil {
			return err
		}
	}
	if cfg.ReplayCmdlineFromPod != "" && !validPodRef(cfg.ReplayCmdlineFromPod) {
		return fmt.Errorf("%w: --replay-cmdline-from-pod %q must be <namespace>/<name> with DNS-1123 parts", ErrInvalidConfig, cfg.ReplayCmdlineFromPod)
	}
	if cfg.TapIface != "" {
		if err := migcontract.ValidateTapIface(cfg.TapIface); err != nil {
			return fmt.Errorf("%w: --tap: %w", ErrInvalidConfig, err)
		}
	}
	if cfg.SandboxID != "" && !adopt.ValidSandboxID(cfg.SandboxID) {
		return fmt.Errorf("%w: --sandbox-id %q is not a single safe sandbox id", ErrInvalidConfig, cfg.SandboxID)
	}
	if cfg.TapNetns != "" {
		if err := migcontract.ValidateTapNetns(cfg.TapNetns); err != nil {
			return fmt.Errorf("%w: --tap-netns: %w", ErrInvalidConfig, err)
		}
	}
	return validateDrives(cfg.DriveIDs, cfg.SharedStorage)
}

// validateMultifdChannels rejects a negative channel count and any
// count above QEMU's uint8 multifd-channels limit (see
// migcontract.MaxMultifdChannels). Zero disables multifd and is valid.
func validateMultifdChannels(channels int) error {
	if channels < 0 {
		return fmt.Errorf("%w: --multifd-channels must be non-negative, got %d", ErrInvalidConfig, channels)
	}
	if channels > migcontract.MaxMultifdChannels {
		return fmt.Errorf("%w: --multifd-channels must be between 0 and %d, got %d", ErrInvalidConfig, migcontract.MaxMultifdChannels, channels)
	}
	return nil
}

// validateQMPSocket rejects a QMP socket path that can only fail later
// with an unnamed dial error. Empty is valid: pod mode resolves the
// socket from the sandbox at runtime (RunSource/RunDestination fill it
// in before dialing), and the CLI supplies a default. A whitespace-
// only or control-character path can never be a real socket; the
// newline case additionally corrupts the KATAMARAN_* marker/log lines
// that echo the path. The value is not trimmed here — a padded path is
// a different path on disk — so padding is rejected, not silently
// rewritten.
func validateQMPSocket(path string) error {
	if path == "" {
		return nil
	}
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("%w: --qmp must not be blank", ErrInvalidConfig)
	}
	if strings.TrimSpace(path) != path {
		return fmt.Errorf("%w: --qmp %q must not have leading or trailing whitespace", ErrInvalidConfig, path)
	}
	for _, r := range path {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: --qmp %q contains control characters", ErrInvalidConfig, path)
		}
	}
	return nil
}

// validateConfigPath applies the same control-character/blank rule to
// the file paths the binaries read or write from configuration.
func validateConfigPath(flag, path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("%w: %s must not be blank", ErrInvalidConfig, flag)
	}
	if strings.TrimSpace(path) != path {
		return fmt.Errorf("%w: %s %q must not have leading or trailing whitespace", ErrInvalidConfig, flag, path)
	}
	for _, r := range path {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: %s %q contains control characters", ErrInvalidConfig, flag, path)
		}
	}
	return nil
}

// validPodRef reports whether ref is "<namespace>/<name>" by delegating
// to parsePodRef, the split the pod-log fetcher applies at runtime, so
// the startup check and the runtime check cannot drift (an extra "/"
// in the name is a DNS failure, not a silent truncation).
func validPodRef(ref string) bool {
	_, _, err := parsePodRef(ref)
	return err == nil
}

// validateTunnelMode accepts the three supported encapsulations plus the
// empty value, which RunSource fills in with the IPIP default.
func validateTunnelMode(mode TunnelMode) error {
	switch mode {
	case "", TunnelModeIPIP, TunnelModeGRE, TunnelModeNone:
		return nil
	}
	return fmt.Errorf("%w: invalid --tunnel-mode %q (valid: ipip, gre, none)", ErrInvalidConfig, mode)
}

// validateDrives checks the drive IDs, which only matter when the storage
// is mirrored over NBD.
func validateDrives(ids []string, sharedStorage bool) error {
	if sharedStorage {
		return nil
	}
	if err := migcontract.ValidateDriveIDs(ids); err != nil {
		return fmt.Errorf("%w: --drive-id: %w", ErrInvalidConfig, err)
	}
	return nil
}
