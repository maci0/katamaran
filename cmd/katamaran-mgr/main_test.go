package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/clispec"
)

func TestSchema(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	_, _, code, handled := clispec.Gate([]string{"schema"}, &stdout, &stderr, "katamaran-mgr", buildinfo.Version, specDoc())
	if !handled || code != 0 || !strings.Contains(stdout.String(), `"clispec":"0.3"`) || !strings.Contains(stdout.String(), buildinfo.Version) {
		t.Fatalf("schema handled=%v code=%d stdout=%s stderr=%s", handled, code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	_, _, code, _ = clispec.Gate([]string{"-o", "json", "schema", "missing"}, &stdout, &stderr, "katamaran-mgr", buildinfo.Version, specDoc())
	clispec.Finish(&stderr, "json", code)
	if code != 2 || !strings.Contains(stderr.String(), `"kind":"usage"`) {
		t.Fatalf("usage code %d stderr %s", code, stderr.String())
	}
}

func TestMigrationImageStartupValidation(t *testing.T) {
	if os.Getenv("KATAMARAN_TEST_IMAGE_STARTUP") == "1" {
		os.Args = []string{"katamaran-mgr"}
		main()
		return
	}
	// "   " passes the character allowlist and then matches no real
	// spec.image, so it must be rejected at startup like an unset value.
	for _, image := range []string{"", "   ", "invalid image"} {
		t.Run(image, func(t *testing.T) {
			t.Setenv("KATAMARAN_TEST_IMAGE_STARTUP", "1")
			t.Setenv("KATAMARAN_MIGRATION_IMAGE", image)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMigrationImageStartupValidation$")
			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
				t.Fatalf("exit = %v, want 2; output: %s", err, output)
			}
			if !strings.Contains(string(output), "KATAMARAN_MIGRATION_IMAGE") {
				t.Fatalf("missing image configuration error: %s", output)
			}
		})
	}
}

func TestWebhookSANStartupValidation(t *testing.T) {
	if os.Getenv("KATAMARAN_TEST_WEBHOOK_STARTUP") == "1" {
		os.Args = []string{"katamaran-mgr", os.Getenv("KATAMARAN_TEST_WEBHOOK_ARG")}
		main()
		return
	}
	// Empty or non-DNS SAN values can never match the webhook Service, so
	// admission would fail open under failurePolicy=Ignore. Reject at startup.
	for _, arg := range []string{
		"--webhook-service=",
		"--webhook-service=bad name!",
		"--webhook-namespace=",
		"--webhook-namespace=bad ns!",
		// Whitespace-only trims to empty and must be rejected, not
		// minted into a cert SAN with padding.
		"--webhook-service=   ",
		"--webhook-namespace=   ",
	} {
		t.Run(arg, func(t *testing.T) {
			t.Setenv("KATAMARAN_TEST_WEBHOOK_STARTUP", "1")
			t.Setenv("KATAMARAN_TEST_WEBHOOK_ARG", arg)
			t.Setenv("KATAMARAN_MIGRATION_IMAGE", "katamaran:dev")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWebhookSANStartupValidation$")
			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
				t.Fatalf("arg %q exit = %v, want 2; output: %s", arg, err, output)
			}
			if !strings.Contains(string(output), "--webhook-") {
				t.Fatalf("arg %q missing webhook flag error: %s", arg, output)
			}
		})
	}
}

func TestResolvePodWaitTimeout(t *testing.T) {
	const defaultTimeout = 60 * time.Second
	tests := []struct {
		name    string
		env     string
		args    []string
		want    time.Duration
		wantErr string
	}{
		{name: "unset keeps the flag default", want: defaultTimeout},
		{name: "whitespace-only env counts as unset", env: "  ", want: defaultTimeout},
		{name: "env overrides the default", env: "5m", want: 5 * time.Minute},
		{name: "padded env parses", env: " 5m ", want: 5 * time.Minute},
		{name: "explicit flag beats env", env: "5m", args: []string{"--pod-wait-timeout=90s"}, want: 90 * time.Second},
		{name: "explicit flag wins over a malformed env", env: "not-a-duration", args: []string{"--pod-wait-timeout=90s"}, want: 90 * time.Second},
		{name: "malformed env is an error", env: "not-a-duration", wantErr: "KATAMARAN_POD_WAIT_TIMEOUT"},
		{name: "unitless env is an error", env: "300", wantErr: "KATAMARAN_POD_WAIT_TIMEOUT"},
		{name: "zero env is an error", env: "0s", wantErr: "must be greater than 0"},
		{name: "negative env is an error", env: "-1m", wantErr: "must be greater than 0"},
		{name: "over-cap env is an error", env: "2h", wantErr: "exceeds maximum"},
		{name: "huge env is an error not overflow", env: "100000h", wantErr: "exceeds maximum"},
		{name: "env at cap is accepted", env: "1h", want: time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KATAMARAN_POD_WAIT_TIMEOUT", tt.env)
			fs := flag.NewFlagSet("katamaran-mgr", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			value := fs.Duration("pod-wait-timeout", defaultTimeout, "")
			if err := fs.Parse(tt.args); err != nil {
				t.Fatalf("Parse(%v): %v", tt.args, err)
			}
			got, err := resolvePodWaitTimeout(fs, *value)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("resolvePodWaitTimeout = %v, want error containing %q", got, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %q, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolvePodWaitTimeout: %v", err)
			}
			if got != tt.want {
				t.Fatalf("resolvePodWaitTimeout = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidatePodWaitTimeoutCapsFlag(t *testing.T) {
	for _, tt := range []struct {
		name string
		d    time.Duration
		ok   bool
	}{
		{"default accepted", 60 * time.Second, true},
		{"at cap accepted", time.Hour, true},
		{"over cap rejected", time.Hour + time.Second, false},
		{"huge rejected", 100000 * time.Hour, false},
		{"zero rejected", 0, false},
		{"negative rejected", -time.Minute, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePodWaitTimeout(tt.d)
			if tt.ok && err != nil {
				t.Fatalf("validatePodWaitTimeout(%v) = %v, want nil", tt.d, err)
			}
			if !tt.ok && err == nil {
				t.Fatalf("validatePodWaitTimeout(%v) = nil, want error", tt.d)
			}
		})
	}
}
