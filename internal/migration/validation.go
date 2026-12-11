package migration

import (
	"errors"
	"fmt"
	"github.com/maci0/katamaran/internal/adopt"
	"regexp"
	"strings"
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
	if cfg.TapIface != "" {
		if err := validateTapIface(cfg.TapIface); err != nil {
			return fmt.Errorf("%w: --tap: %w", ErrInvalidConfig, err)
		}
	}
	if cfg.SandboxID != "" && !adopt.ValidSandboxID(cfg.SandboxID) {
		return fmt.Errorf("%w: --sandbox-id %q is not a single safe sandbox id", ErrInvalidConfig, cfg.SandboxID)
	}
	if cfg.TapNetns != "" {
		if err := validateTapNetns(cfg.TapNetns); err != nil {
			return fmt.Errorf("%w: --tap-netns: %w", ErrInvalidConfig, err)
		}
	}
	return validateDrives(cfg.DriveIDs, cfg.SharedStorage)
}

// validateMultifdChannels rejects a negative channel count. Zero disables
// multifd and is valid.
func validateMultifdChannels(channels int) error {
	if channels < 0 {
		return fmt.Errorf("%w: --multifd-channels must be non-negative, got %d", ErrInvalidConfig, channels)
	}
	return nil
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
	if err := validateDriveIDs(ids); err != nil {
		return fmt.Errorf("%w: --drive-id: %w", ErrInvalidConfig, err)
	}
	return nil
}

// validIfaceName matches Linux network interface names. IFNAMSIZ is 16 (15 usable
// chars). Allows alphanumerics, dots, hyphens, underscores, colons, and @ (VLAN).
var validIfaceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@:\-]{0,14}$`)

// validNetnsPath matches safe network namespace paths such as /proc/<pid>/ns/net
// or /var/run/netns/<name>. Only allows alphanumerics and common path characters.
var validNetnsPath = regexp.MustCompile(`^/[a-zA-Z0-9][a-zA-Z0-9/_.\-]*$`)

// ValidateTapIface checks that name is a valid Linux network interface name.
func ValidateTapIface(name string) error { return validateTapIface(name) }

func validateTapIface(name string) error {
	if !validIfaceName.MatchString(name) {
		return fmt.Errorf("invalid tap interface name: %q", name)
	}
	return nil
}

// maxNetnsPathLen caps the netns path at 256 bytes. The bound is in bytes
// because the path is handed to the kernel as a byte string, and a netns
// name is a filesystem entry that can hold arbitrary bytes; the allowlist
// below then narrows it to ASCII anyway.
const maxNetnsPathLen = 256

// ValidateTapNetns checks that path is a safe network namespace path.
func ValidateTapNetns(path string) error { return validateTapNetns(path) }

func validateTapNetns(path string) error {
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

// validDriveID matches QEMU block device IDs (e.g., "drive-virtio-disk0").
// Only allows alphanumerics, hyphens, underscores, and dots.
var validDriveID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._\-]{0,255}$`)

// validateDriveID checks that id is a safe QEMU block device identifier.
func validateDriveID(id string) error {
	if !validDriveID.MatchString(id) {
		return fmt.Errorf("invalid drive ID: %q", id)
	}
	return nil
}

// validateDriveIDs validates each ID and rejects duplicates.
func validateDriveIDs(ids []string) error {
	if len(ids) == 0 {
		return fmt.Errorf("at least one drive ID is required")
	}
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if err := validateDriveID(id); err != nil {
			return err
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("duplicate drive ID: %q", id)
		}
		seen[id] = struct{}{}
	}
	return nil
}
