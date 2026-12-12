package nodecli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/buildinfo"
)

func TestRun_Help(t *testing.T) {
	t.Parallel()
	for _, flag := range []string{"--help", "-h"} {
		t.Run(flag, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), []string{flag}, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("exit code %d, want 0; stderr: %s", code, stderr.String())
			}
			// "Usage:" distinguishes the help banner from the version line, which also
			// contains "katamaran".
			if !strings.Contains(stdout.String(), "Usage:") {
				t.Fatalf("expected usage output containing 'Usage:', got: %s", stdout.String())
			}
		})
	}
}

func TestRun_Version(t *testing.T) {
	t.Parallel()
	for _, flag := range []string{"--version", "-v"} {
		t.Run(flag, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), []string{flag}, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("exit code %d, want 0; stderr: %s", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), buildinfo.Version) {
				t.Fatalf("expected version %q in output, got: %s", buildinfo.Version, stdout.String())
			}
		})
	}
}

func TestRun_OutputFlagAsFlagValue(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--qmp", "-o", "json", "--mode", "dest"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit %d, want 2; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "unexpected arguments: json") {
		t.Fatalf("stderr: %s", stderr.String())
	}
	if strings.Contains(stderr.String(), `"error"`) {
		t.Fatalf("auto mode must not emit a JSON envelope: %s", stderr.String())
	}
}

func TestRun_SchemaAndJSONFailure(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"schema"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("schema exit %d stderr %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"clispec":"0.3"`) || !strings.Contains(stdout.String(), buildinfo.Version) {
		t.Fatalf("schema stdout: %s", stdout.String())
	}
	if !strings.Contains(stdout.String(), `"piped":"text"`) || !strings.Contains(stdout.String(), `"name":"migrate"`) {
		t.Fatalf("schema shape: %s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"-o", "json", "--nope"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("usage exit %d", code)
	}
	lines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
	last := lines[len(lines)-1]
	if !strings.Contains(last, `"kind":"usage"`) {
		t.Fatalf("envelope: %s", last)
	}

	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"-o", "text", "version"}, &stdout, &stderr)
	if code != 0 || strings.HasPrefix(stdout.String(), "{") {
		t.Fatalf("text version %d %q", code, stdout.String())
	}
}

func TestRun_MissingMode(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--mode") {
		t.Fatalf("expected mode error in stderr, got: %s", stderr.String())
	}
}

func TestRun_InvalidMode(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--mode", "invalid"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "invalid --mode") {
		t.Fatalf("expected invalid mode error, got: %s", stderr.String())
	}
}

func TestRun_UnexpectedArgs(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"foo", "bar"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "unexpected arguments") {
		t.Fatalf("expected unexpected args error, got: %s", stderr.String())
	}
}

func TestRun_UnknownFlag(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--nonexistent-flag"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "nonexistent-flag") {
		t.Fatalf("expected error mentioning unknown flag, got: %s", stderr.String())
	}
}

func TestRun_InvalidLogFormat(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--mode", "source", "--log-format", "yaml"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "invalid log format") {
		t.Fatalf("expected log format error, got: %s", stderr.String())
	}
}

// Tests below this point exercise Run() past the logging.SetupLogger() call,
// which calls slog.SetDefault() and mutates global state. They must not be
// parallel. Tests above this block that exit before reaching SetupLogger are
// safe for parallel.

func TestRun_NegativeMultifd(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--mode", "source", "--multifd-channels", "-1"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--multifd-channels") {
		t.Fatalf("expected multifd error, got: %s", stderr.String())
	}
}

func TestRun_SourceNegativeAutoDowntimeFloor(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source",
		"--dest-ip", "10.0.0.1",
		"--vm-ip", "10.0.0.2",
		"--auto-downtime",
		"--auto-downtime-floor-ms", "-1",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--auto-downtime-floor-ms") {
		t.Fatalf("expected auto-downtime-floor-ms error, got: %s", stderr.String())
	}
}

func TestRun_SourceAutoDowntimeFloorAboveCap(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source",
		"--dest-ip", "10.0.0.1",
		"--vm-ip", "10.0.0.2",
		"--auto-downtime",
		"--auto-downtime-floor-ms", "60001",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--auto-downtime-floor-ms") {
		t.Fatalf("expected auto-downtime-floor-ms error, got: %s", stderr.String())
	}
}

func TestRun_SourceNegativeCNIConvergenceDelay(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source",
		"--dest-ip", "10.0.0.1",
		"--vm-ip", "10.0.0.2",
		"--cni-convergence-delay", "-1s",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--cni-convergence-delay") {
		t.Fatalf("expected cni-convergence-delay error, got: %s", stderr.String())
	}
}

func TestRun_SourceMissingRequiredFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--mode", "source", "--dest-ip", "10.0.0.1"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	out := stderr.String()
	if !strings.Contains(out, "--vm-ip") || !strings.Contains(out, "--pod-name + --pod-namespace") {
		t.Fatalf("expected error listing both flag options, got: %s", out)
	}
}

func TestRun_SourcePodFlagsAccepted(t *testing.T) {
	// Source mode with --pod-name/--pod-namespace should pass flag parsing and
	// XOR validation, then fail later when migration tries to resolve the pod.
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source",
		"--dest-ip", "10.0.0.1",
		"--pod-name", "foo", "--pod-namespace", "bar",
		"--tunnel-mode", "none",
	}, &stdout, &stderr)
	// The XOR check must pass; downstream code fails because no Kubernetes
	// service-account context is available in the unit test.
	if code != 1 {
		t.Fatalf("exit code %d, want 1 (validation accepted pod flags, runtime lookup failed); stderr: %s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "exactly one of") {
		t.Fatalf("XOR error fired despite valid pod flags, got: %s", stderr.String())
	}
}

func TestRun_SourcePartialPodFlagsRejected(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source",
		"--dest-ip", "10.0.0.1",
		"--pod-name", "foo",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--pod-name and --pod-namespace must be supplied together") {
		t.Fatalf("expected partial pod-pair error, got: %s", stderr.String())
	}
}

func TestRun_SourceBothFlagPairsRejected(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source",
		"--dest-ip", "10.0.0.1",
		"--qmp", "/tmp/qmp.sock",
		"--vm-ip", "10.0.0.2",
		"--pod-name", "foo", "--pod-namespace", "bar",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	out := stderr.String()
	if !strings.Contains(out, "cannot be combined") {
		t.Fatalf("expected mixing-error mentioning combined flags, got: %s", out)
	}
}

func TestRun_SourceInvalidDestIP(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--mode", "source", "--dest-ip", "not-an-ip", "--qmp", "/tmp/qmp.sock", "--vm-ip", "10.0.0.1"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--dest-ip") {
		t.Fatalf("expected dest-ip error, got: %s", stderr.String())
	}
}

func TestRun_SourceInvalidVMIP(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--mode", "source", "--dest-ip", "10.0.0.1", "--qmp", "/tmp/qmp.sock", "--vm-ip", "not-an-ip"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--vm-ip") {
		t.Fatalf("expected vm-ip error, got: %s", stderr.String())
	}
}

func TestRun_SourceIPFamilyMismatch(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--mode", "source", "--dest-ip", "10.0.0.1", "--qmp", "/tmp/qmp.sock", "--vm-ip", "fd00::1"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "mismatch") {
		t.Fatalf("expected family mismatch error, got: %s", stderr.String())
	}
}

func TestRun_SourceZonedIPRejected(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--mode", "source", "--dest-ip", "fe80::1%eth0", "--qmp", "/tmp/qmp.sock", "--vm-ip", "fe80::2%eth0"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--dest-ip") {
		t.Fatalf("expected dest-ip zone error, got: %s", stderr.String())
	}
}

func TestRun_SourceInvalidTunnelMode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source", "--dest-ip", "10.0.0.1", "--qmp", "/tmp/qmp.sock", "--vm-ip", "10.0.0.2",
		"--tunnel-mode", "invalid",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--tunnel-mode") {
		t.Fatalf("expected tunnel mode error, got: %s", stderr.String())
	}
}

func TestRun_SourceInvalidDowntime(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source", "--dest-ip", "10.0.0.1", "--qmp", "/tmp/qmp.sock", "--vm-ip", "10.0.0.2",
		"--downtime", "0",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--downtime") {
		t.Fatalf("expected downtime error, got: %s", stderr.String())
	}
}

func TestRun_SourceDowntimeUpperBound(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source", "--dest-ip", "10.0.0.1", "--qmp", "/tmp/qmp.sock", "--vm-ip", "10.0.0.2",
		"--downtime", "70000",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--downtime") {
		t.Fatalf("expected downtime error, got: %s", stderr.String())
	}
}

func TestRun_SourceBadQMPSocket(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source",
		"--dest-ip", "10.0.0.1", "--vm-ip", "10.0.0.2",
		"--qmp", "/nonexistent/qmp.sock",
		"--tunnel-mode", "none",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "QMP") {
		t.Fatalf("expected QMP-related error in stderr, got: %s", stderr.String())
	}
}

func TestRun_DestBadQMPSocket(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "dest",
		"--qmp", "/nonexistent/qmp.sock",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "QMP") {
		t.Fatalf("expected QMP-related error in stderr, got: %s", stderr.String())
	}
}

// A rejected configuration value is an argument error, not a failed
// migration: a script that tells exit 1 (retry) from exit 2 (fix the
// command line) depends on the distinction.
func TestRun_InvalidConfigExitsTwo(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"BadTap", []string{"--mode", "dest", "--tap", "tap0;tap1"}, "--tap"},
		{"BadTapNetns", []string{"--mode", "dest", "--tap", "tap0", "--tap-netns", "/proc/1/ns/../net"}, "--tap-netns"},
		{"BadDriveID", []string{"--mode", "dest", "--drive-id", "disk;0"}, "--drive-id"},
		{"NegativeMultifdDest", []string{"--mode", "dest", "--multifd-channels", "-1"}, "--multifd-channels"},
		{"NegativeMultifdSource", []string{"--mode", "source", "--multifd-channels", "-1"}, "--multifd-channels"},
		{"DuplicateDriveID", []string{"--mode", "dest", "--drive-id", "disk0,disk0"}, "duplicate drive ID"},
		{"PaddedQMPSocket", []string{"--mode", "dest", "--qmp", " /nonexistent/qmp.sock "}, "--qmp"},
		{"CmdlineWithoutPod", []string{
			"--mode", "source", "--dest-ip", "10.0.0.1", "--vm-ip", "10.244.1.5",
			"--emit-cmdline-to", "/tmp/cmdline",
		}, "--emit-cmdline-to requires pod mode"},
		{"BadTunnelMode", []string{
			"--mode", "source", "--dest-ip", "10.0.0.1", "--vm-ip", "10.244.1.5",
			"--tunnel-mode", "vxlan",
		}, "invalid --tunnel-mode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), tt.args, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("exit code %d, want 2 for a rejected flag value; stderr: %s", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.want) {
				t.Fatalf("expected error mentioning %q, got: %s", tt.want, stderr.String())
			}
			if !strings.Contains(stderr.String(), "Usage:") {
				t.Fatalf("config error should print the usage banner, got: %s", stderr.String())
			}
		})
	}
}

func TestRun_DestIgnoredSourceFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	// Migration will fail (bad socket), but the warning should still be printed.
	code := Run(context.Background(), []string{
		"--mode", "dest",
		"--dest-ip", "10.0.0.1",
		"--pod-name", "source-pod",
		"--pod-namespace", "default",
		"--qmp", "/nonexistent/qmp.sock",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1 for bad socket; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "ignored in dest mode") {
		t.Fatalf("expected warning about ignored source flags, got stderr: %s", stderr.String())
	}
}

func TestRun_DestSourcePodFlagsAcceptedWithoutIgnoredWarning(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "dest",
		"--pod-name", "source-pod",
		"--pod-namespace", "default",
		"--qmp", "/nonexistent/qmp.sock",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1 for bad socket; stderr: %s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "ignored in dest mode") {
		t.Fatalf("source pod flags should be meaningful in dest mode, got stderr: %s", stderr.String())
	}
}

func TestRun_DestPartialSourcePodFlagsRejected(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "dest",
		"--pod-name", "source-pod",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--pod-name and --pod-namespace must be supplied together") {
		t.Fatalf("expected source pod pair error, got: %s", stderr.String())
	}
}

func TestRun_DestRejectsReplayCmdlineConflict(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "dest",
		"--replay-cmdline", "/tmp/source-qemu.cmdline",
		"--replay-cmdline-from-pod", "default/source-pod",
	}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "mutually exclusive") {
		t.Fatalf("expected replay-cmdline conflict error, got: %s", stderr.String())
	}
}

func TestRun_SourceIgnoredDestFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source",
		"--dest-ip", "10.0.0.1", "--vm-ip", "10.0.0.2",
		"--tap", "tap0",
		"--dest-pod-name", "dest-pod",
		"--dest-pod-namespace", "default",
		"--qmp", "/nonexistent/qmp.sock",
		"--tunnel-mode", "none",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1 for bad socket; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "ignored in source mode") {
		t.Fatalf("expected warning about ignored dest flags, got stderr: %s", stderr.String())
	}
}

func TestRun_CaseInsensitiveMode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--mode", "SOURCE"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	out := stderr.String()
	if strings.Contains(out, "invalid --mode") {
		t.Fatalf("uppercase --mode rejected as invalid: %s", out)
	}
	if !strings.Contains(out, "--dest-ip") {
		t.Fatalf("expected missing flags error (mode accepted), got: %s", out)
	}
}

func TestRun_AutoDowntimeOverridesDowntimeWarning(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source",
		"--dest-ip", "10.0.0.1", "--vm-ip", "10.0.0.2",
		"--downtime", "50", "--auto-downtime",
		"--qmp", "/nonexistent/qmp.sock",
		"--tunnel-mode", "none",
	}, &stdout, &stderr)
	// Bad QMP socket must surface as exit 1, which guarantees the warning was
	// emitted on the path through to migration, not because validation
	// short-circuited before the auto-downtime check ran.
	if code != 1 {
		t.Fatalf("exit code %d, want 1 for bad QMP socket; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--auto-downtime overrides --downtime") {
		t.Fatalf("expected warning about --auto-downtime overriding --downtime, got stderr: %s", stderr.String())
	}
}

func TestRun_AutoDowntimeFloorWithoutAutoWarning(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source",
		"--dest-ip", "10.0.0.1", "--vm-ip", "10.0.0.2",
		"--auto-downtime-floor-ms", "50",
		"--qmp", "/nonexistent/qmp.sock",
		"--tunnel-mode", "none",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1 for bad QMP socket; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--auto-downtime-floor-ms is ignored without --auto-downtime") {
		t.Fatalf("expected warning about ignored auto-downtime floor, got stderr: %s", stderr.String())
	}
}

func TestRun_CaseInsensitiveTunnelMode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "source",
		"--dest-ip", "10.0.0.1", "--vm-ip", "10.0.0.2",
		"--tunnel-mode", "GRE",
		"--qmp", "/nonexistent/qmp.sock",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1 (accepted tunnel mode, failed at QMP)", code)
	}
	out := stderr.String()
	if strings.Contains(out, "invalid --tunnel-mode") {
		t.Fatalf("uppercase --tunnel-mode rejected as invalid: %s", out)
	}
}

// An expired caller context is an interruption, not a failed migration:
// the schema declares exit 130 for SIGINT/SIGTERM, and the signal path
// cancels the context the same way. Internal budgets (storage sync,
// migration) derive from it, so their expiry wraps
// context.DeadlineExceeded and must exit 130 too, not 1.
func TestRun_ExpiredContextExits130(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	for name, ctx := range map[string]context.Context{"cancelled": cancelled, "deadline": expired} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Run(ctx, []string{
				"--mode", "source",
				"--dest-ip", "10.0.0.1", "--vm-ip", "10.0.0.2",
				"--qmp", "/nonexistent/qmp.sock",
				"--tunnel-mode", "none",
			}, &stdout, &stderr)
			if code != 130 {
				t.Fatalf("exit code %d, want 130 for %s context; stderr: %s", code, name, stderr.String())
			}
		})
	}
}

// A padded comma-separated --drive-id list (the shape a manifest
// template or a hand-edited Job arg produces) is two disk IDs, not a
// second ID with a leading space: the run must reach the QMP dial and
// fail there (exit 1), not exit 2 naming a space.
func TestRun_PaddedDriveIDListAccepted(t *testing.T) {
	// Not parallel: this run gets past SetupLogger, which swaps the global
	// slog default to this test's stderr; parallel siblings would then
	// write into each other's buffers (a data race under -race).
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{
		"--mode", "dest",
		"--qmp", "/nonexistent/qmp.sock",
		"--drive-id", "drive-virtio-disk0, drive-virtio-disk1",
	}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1; stderr: %s", code, stderr.String())
	}
}
