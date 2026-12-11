package images

import (
	"strings"
	"testing"
)

// longRunning maps each shipped image that runs as a daemon to whether
// it must declare a HEALTHCHECK. The katamaran CLI image is excluded:
// it exits on each invocation, so a healthcheck would probe a dead
// process path that never applies.
var longRunning = map[string]bool{
	"Dockerfile":           false,
	"Dockerfile.dashboard": true,
	"Dockerfile.factory":   true,
	"Dockerfile.mgr":       true,
}

// TestLongRunningImagesDeclareHealthcheck pins the shipped-artifact
// contract: every daemon image carries a HEALTHCHECK so standalone
// container runtimes (podman/docker without Kubernetes probes) can
// tell a wedged server from a healthy one.
func TestLongRunningImagesDeclareHealthcheck(t *testing.T) {
	for name, want := range longRunning {
		has := strings.Contains(readDockerfile(t, name), "HEALTHCHECK ")
		if want && !has {
			t.Errorf("%s: long-running server image has no HEALTHCHECK", name)
		}
		if !want && has {
			t.Errorf("%s: short-lived CLI image must not declare a HEALTHCHECK", name)
		}
	}
}

// TestRuntimeUsersAreNumeric pins USER to uid:gid form. Kubelet's
// runAsNonRoot check rejects images that declare USER by name (see
// deploy/manager.yaml), and a numeric USER keeps working even if the
// passwd entry is ever dropped from the runtime stage.
func TestRuntimeUsersAreNumeric(t *testing.T) {
	for name, want := range dockerfiles {
		if !want.requiresUser {
			continue
		}
		for _, line := range strings.Split(readDockerfile(t, name), "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "USER ") {
				continue
			}
			if trimmed != "USER 1000:1000" {
				t.Errorf("%s: USER must be numeric 1000:1000 to match the pod securityContexts: %s", name, trimmed)
			}
		}
	}
}

// TestLicenseShipsWithBinaries pins that every runtime stage installs
// the GPL-3.0 text beside the binaries it covers, under the FHS
// license directory, instead of relying on the OCI label alone.
func TestLicenseShipsWithBinaries(t *testing.T) {
	const want = "COPY LICENSE /usr/share/licenses/katamaran/LICENSE"
	for name := range dockerfiles {
		if !strings.Contains(readDockerfile(t, name), want) {
			t.Errorf("%s: runtime stage does not ship the license text (%s)", name, want)
		}
	}
}
