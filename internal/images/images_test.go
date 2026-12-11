// Package images owns the invariants of the four shipped container images:
// digest-pinned bases, exec-form entrypoints, a declared SIGTERM stop
// signal, OCI labels, and a documented reason for every image that has to
// run as root. It holds no code.
package images

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dockerfiles maps each shipped image to the permissions its runtime stage
// must justify. requiresUser is false only for the node-agent image, which
// the DaemonSet runs privileged as root (deploy/daemonset.yaml).
var dockerfiles = map[string]struct {
	requiresUser bool
}{
	"Dockerfile":           {requiresUser: false},
	"Dockerfile.dashboard": {requiresUser: true},
	"Dockerfile.factory":   {requiresUser: true},
	"Dockerfile.mgr":       {requiresUser: true},
}

const rootRationaleMarker = "No USER:"

// repoRoot walks up from the test's working directory to the module root.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test working directory")
		}
		dir = parent
	}
}

func readDockerfile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(repoRoot(t), name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(raw)
}

func TestBaseImagesAreDigestPinned(t *testing.T) {
	for name := range dockerfiles {
		for _, line := range strings.Split(readDockerfile(t, name), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "FROM ") {
				continue
			}
			if !strings.Contains(line, "@sha256:") {
				t.Errorf("%s: base image is not digest-pinned: %s", name, line)
			}
		}
	}
	// scripts/build-minikube-modules.sh generates its builder Dockerfile
	// inline; its external FROM (ubuntu) is a shipped-toolchain pin too,
	// so the same digest rule applies. The second FROM names the first
	// stage (FROM toolchain AS builder) and carries no registry ref.
	mods := readDockerfile(t, "scripts/build-minikube-modules.sh")
	for _, line := range strings.Split(mods, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "FROM ") {
			continue
		}
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			t.Errorf("scripts/build-minikube-modules.sh: FROM with no image: %s", line)
			continue
		}
		if fields[1] == "toolchain" {
			continue
		}
		if !strings.Contains(line, "@sha256:") {
			t.Errorf("scripts/build-minikube-modules.sh: base image is not digest-pinned: %s", line)
		}
	}
}

func TestEntrypointsAreExecForm(t *testing.T) {
	for name := range dockerfiles {
		found := false
		for _, line := range strings.Split(readDockerfile(t, name), "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "ENTRYPOINT ") {
				continue
			}
			found = true
			if !strings.HasPrefix(trimmed, `ENTRYPOINT ["`) {
				t.Errorf("%s: ENTRYPOINT must be exec form so PID 1 is the binary: %s", name, trimmed)
			}
		}
		if !found {
			t.Errorf("%s: no ENTRYPOINT", name)
		}
	}
}

// TestHealthchecksAreExecForm pins the healthcheck command form. A shell-form
// HEALTHCHECK runs through /bin/sh -c, and a bare command name hides a missing
// binary until a container is actually probed. No HEALTHCHECK may use a shell
// at all: the factory probe is the binary's own exec-form `probe` subcommand
// (Status RPC), stronger than the old `test -S` shell probe which passed on
// stale socket files.
func TestHealthchecksAreExecForm(t *testing.T) {
	for name := range dockerfiles {
		lines := strings.Split(readDockerfile(t, name), "\n")
		for i, line := range lines {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "HEALTHCHECK ") {
				continue
			}
			// The CMD may continue on the next line after a trailing backslash.
			probe := trimmed
			if strings.HasSuffix(trimmed, `\`) && i+1 < len(lines) {
				probe += " " + strings.TrimSpace(lines[i+1])
			}
			if !strings.Contains(probe, "CMD [") {
				t.Errorf("%s: HEALTHCHECK CMD must be exec form: %s", name, probe)
			}
			if strings.Contains(probe, "/bin/sh") || strings.Contains(probe, "sh\", \"-c\"") {
				t.Errorf("%s: HEALTHCHECK must not invoke a shell: %s", name, probe)
			}
		}
	}
}

// TestStopSignalIsSIGTERM pins the stop signal. Every shipped binary exits
// on SIGTERM, and an undeclared STOPSIGNAL leaves the engine guessing,
// which falls through to SIGKILL once the grace period expires.
func TestStopSignalIsSIGTERM(t *testing.T) {
	for name := range dockerfiles {
		found := false
		for _, line := range strings.Split(readDockerfile(t, name), "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "STOPSIGNAL ") {
				continue
			}
			found = true
			if trimmed != "STOPSIGNAL SIGTERM" {
				t.Errorf("%s: STOPSIGNAL must be SIGTERM, the signal the binary handles: %s", name, trimmed)
			}
		}
		if !found {
			t.Errorf("%s: no STOPSIGNAL", name)
		}
	}
}

// licenseLabels pins the exact SPDX expression per image. The factory
// binary embeds the vendored Apache-2.0 cachepb bindings, so
// Dockerfile.factory is GPL-3.0-or-later AND Apache-2.0. The node image
// bundles that factory binary but its entrypoint (katamaran) and the
// shim do not link cachepb, so its label stays GPL-only and the Apache
// text ships beside the bundled factory binary without being named in
// the label. The dashboard embeds MIT bundles (see
// TestLicenseShipsWithBinaries and internal/dashboard/assets/ATTRIBUTION.md),
// so its expression includes MIT. A wrong SPDX id is worse than a
// missing label, so pin every value exactly.
var licenseLabels = map[string]string{
	"Dockerfile":           `org.opencontainers.image.licenses="GPL-3.0-or-later"`,
	"Dockerfile.dashboard": `org.opencontainers.image.licenses="GPL-3.0-or-later AND MIT"`,
	"Dockerfile.factory":   `org.opencontainers.image.licenses="GPL-3.0-or-later AND Apache-2.0"`,
	"Dockerfile.mgr":       `org.opencontainers.image.licenses="GPL-3.0-or-later"`,
}

func TestOCILabels(t *testing.T) {
	required := []string{
		"org.opencontainers.image.title",
		"org.opencontainers.image.source",
		"org.opencontainers.image.documentation",
		"org.opencontainers.image.description",
		"org.opencontainers.image.version=",
		// Provenance: which commit built the image and when that commit
		// landed (RFC3339 from SOURCE_DATE_EPOCH, never the build clock).
		// Without them an operator holding only a pulled image cannot
		// tell which source it came from; the SBOM/provenance attestations
		// release.yml attaches live outside the image config.
		"org.opencontainers.image.revision=",
		"org.opencontainers.image.created=",
	}
	for name := range dockerfiles {
		body := readDockerfile(t, name)
		for _, label := range required {
			if !strings.Contains(body, label) {
				t.Errorf("%s: missing %s label", name, label)
			}
		}
		if want := licenseLabels[name]; !strings.Contains(body, want) {
			t.Errorf("%s: licenses label must be exactly %s (matching the license texts shipped in the image)", name, want)
		}
	}
}

// TestSourceDateEpochIsPinned pins the reproducible-image contract: every
// builder stage declares SOURCE_DATE_EPOCH and exports it, so layer
// timestamps derive from the commit date BuildKit passes in (or the epoch
// default locally) instead of the build clock, and exports GOENV=off so
// the host's per-user go-env file (e.g. a GOFLAGS=-tags=... set with
// `go env -w`) cannot reach the shipped binary, mirroring the Makefile.
func TestSourceDateEpochIsPinned(t *testing.T) {
	for name := range dockerfiles {
		body := readDockerfile(t, name)
		if !strings.Contains(body, "ARG SOURCE_DATE_EPOCH=") {
			t.Errorf("%s: builder stage does not declare SOURCE_DATE_EPOCH", name)
		}
		if !strings.Contains(body, "SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH}") {
			t.Errorf("%s: builder stage does not export SOURCE_DATE_EPOCH to the build", name)
		}
		if !strings.Contains(body, "GOENV=off") {
			t.Errorf("%s: builder stage does not export GOENV=off; the host go-env file must not reach the build", name)
		}
	}
}

// TestRuntimeUserIsJustified pins the least-privilege rule: every image that
// can drop root must, and the one that cannot has to say why in the file.
func TestRuntimeUserIsJustified(t *testing.T) {
	for name, want := range dockerfiles {
		body := readDockerfile(t, name)
		hasUser := false
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "USER ") {
				hasUser = true
			}
		}
		switch {
		case want.requiresUser && !hasUser:
			t.Errorf("%s: runtime stage has no USER", name)
		case !want.requiresUser && !strings.Contains(body, rootRationaleMarker):
			t.Errorf("%s: runs as root without a %q rationale in the file", name, rootRationaleMarker)
		}
	}
}
