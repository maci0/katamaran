package images

import (
	"regexp"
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

var apkPinRe = regexp.MustCompile(`[a-z0-9][a-z0-9.-]*==[0-9]`)

// TestApkPinsAreExact pins that every apk package in a runtime stage
// carries an exact == version. A floating apk add lets a repository
// republish change the shipped binary silently between two builds of
// the same source, which is the drift the pinned base digest exists
// to exclude; the pin value itself lives in the Dockerfile, next to
// the comment naming the Alpine release it belongs to.
func TestApkPinsAreExact(t *testing.T) {
	for name := range dockerfiles {
		lines := strings.Split(readDockerfile(t, name), "\n")
		for i, line := range lines {
			if !strings.Contains(line, "apk add") {
				continue
			}
			// Continuation lines belong to the same RUN; collect them
			// so a wrapped pin list is checked whole.
			stmt := line
			for strings.HasSuffix(strings.TrimSpace(stmt), `\`) && i+1 < len(lines) {
				i++
				stmt += " " + strings.TrimSpace(lines[i])
			}
			// Drop the flags; everything after them must be name==ver.
			fields := strings.Fields(stmt)
			apkAt := -1
			for j, f := range fields {
				if f == "add" {
					apkAt = j
					break
				}
			}
			if apkAt < 0 {
				t.Errorf("%s: apk add with no add token: %s", name, stmt)
				continue
			}
			for _, f := range fields[apkAt+1:] {
				if f == `\` || strings.HasPrefix(f, "-") {
					continue
				}
				if !apkPinRe.MatchString(f) {
					t.Errorf("%s: apk package without exact == pin: %s", name, f)
				}
			}
		}
	}
}

// TestNodeImageShipsNsenter pins the node-agent image's runtime
// dependency honesty: the migration path shells out to nsenter with
// long options (--net=<file> in internal/migration, --target 1
// --mount [--pid] in deploy/daemonset.yaml), which busybox nsenter
// cannot parse, so util-linux-misc (the package shipping /usr/bin/
// nsenter in Alpine) must stay in the apk line. Dropping it breaks
// every netns-crossing migration on a fresh node only.
func TestNodeImageShipsNsenter(t *testing.T) {
	body := readDockerfile(t, "Dockerfile")
	if !strings.Contains(body, "util-linux-misc==") {
		t.Errorf("Dockerfile: node image does not install util-linux-misc (nsenter): " +
			"internal/migration and deploy/daemonset.yaml invoke nsenter --net=/--target/--mount, " +
			"which busybox nsenter rejects")
	}
}

// TestFactorySocketDirIsNotWorldTraversable pins the factory image's
// socket directory mode. The socket itself is chmod 0600 by the binary
// (cmd/katamaran-factory), but a 0755 directory lets every local uid
// traverse to it and probe its presence; 0750 keeps traversal to the
// factory group, which is the only other principal that needs it.
func TestFactorySocketDirIsNotWorldTraversable(t *testing.T) {
	body := readDockerfile(t, "Dockerfile.factory")
	if !strings.Contains(body, "chmod 0750 /var/run/katamaran") {
		t.Errorf("Dockerfile.factory: socket dir must be 0750 (factory-owned, not world-traversable)")
	}
	if strings.Contains(body, "chmod 0755 /var/run/katamaran") {
		t.Errorf("Dockerfile.factory: socket dir regressed to world-traversable 0755")
	}
}

// TestShippedBinariesAreNotRuntimeUserOwned pins that no runtime stage
// grants ownership of a shipped binary to the runtime user. The runtime
// user needs execute only; owning the executable would let a
// compromised daemon process rewrite the binary it restarts from. The
// other three images already ship root-owned binaries with USER set
// (or, for the node image, root by documented necessity).
func TestShippedBinariesAreNotRuntimeUserOwned(t *testing.T) {
	for name := range dockerfiles {
		for _, line := range strings.Split(readDockerfile(t, name), "\n") {
			if strings.Contains(line, "COPY --chown=") && strings.Contains(line, "--from=builder") {
				t.Errorf("%s: shipped binary COPY grants ownership to the runtime user: %s", name, strings.TrimSpace(line))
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

// TestExposedPortsMatchListenDefaults pins EXPOSE to each binary's
// default --addr (:8080 dashboard, :8081 + :9443 mgr). A stale EXPOSE
// misdocuments the shipped artifact: `docker run -P` publishes the
// wrong port and compose/kubectl tooling reads a port nothing listens
// on. The factory has no TCP listener (Unix socket only), so it must
// declare none.
func TestExposedPortsMatchListenDefaults(t *testing.T) {
	for name, want := range map[string]string{
		"Dockerfile.dashboard": "EXPOSE 8080",
		"Dockerfile.mgr":       "EXPOSE 8081 9443",
	} {
		if !strings.Contains(readDockerfile(t, name), want) {
			t.Errorf("%s: must declare %q (the binary default listen addr)", name, want)
		}
	}
	if body := readDockerfile(t, "Dockerfile.factory"); strings.Contains(body, "EXPOSE ") {
		t.Errorf("Dockerfile.factory: Unix-socket-only server must not EXPOSE a TCP port")
	}
}

// TestHealthcheckPortsMatchListenDefaults pins the busybox-wget
// HEALTHCHECK URLs to the same defaults EXPOSE documents. A drifted
// port makes the probe permanently fail a healthy daemon (standalone
// runtimes restart it forever) or pass a dead one.
func TestHealthcheckPortsMatchListenDefaults(t *testing.T) {
	for name, want := range map[string]string{
		"Dockerfile.dashboard": "http://localhost:8080/healthz",
		"Dockerfile.mgr":       "http://localhost:8081/healthz",
	} {
		if !strings.Contains(readDockerfile(t, name), want) {
			t.Errorf("%s: HEALTHCHECK must probe %s (binary default --addr)", name, want)
		}
	}
}

// TestDashboardWorkdirIsNotRuntimeOwned pins that the dashboard
// workdir /app stays root-owned. COPY --from=builder already ships
// the binary root-owned, but WORKDIR created under USER would hand
// the directory to the runtime user, letting a compromised process
// write beside the binary when readOnlyRootFilesystem is unset.
func TestDashboardWorkdirIsNotRuntimeOwned(t *testing.T) {
	body := readDockerfile(t, "Dockerfile.dashboard")
	if !strings.Contains(body, "chown root:root /app") {
		t.Errorf("Dockerfile.dashboard: /app must stay root-owned (chown root:root /app); " +
			"a runtime-owned workdir lets a compromised dashboard write beside its binary")
	}
}

// TestDockerignoreKeepsCopySourcesInContext pins that .dockerignore
// cannot hide a file a shipped Dockerfile COPYs. The historical
// pattern that excluded every suffixed Dockerfile from context only
// seemed safe because BuildKit reads -f files out-of-band, while the
// license COPYs named in-context paths. Guard the actual COPY
// sources: no ignore pattern may exclude a shipped license path or
// the go.mod the builders COPY.
func TestDockerignoreKeepsCopySourcesInContext(t *testing.T) {
	lines := strings.Split(readDockerfile(t, ".dockerignore"), "\n")
	protected := []string{
		"internal/factory/cachepb/LICENSE-APACHE-2.0",
		"internal/dashboard/assets/chart-4.5.1.LICENSE.txt",
		"internal/dashboard/assets/tailwind-3.4.17.LICENSE.txt",
		"LICENSE",
		"go.mod",
		"go.sum",
	}
	for _, line := range lines {
		pat := strings.TrimSpace(line)
		if pat == "" || strings.HasPrefix(pat, "#") {
			continue
		}
		for _, src := range protected {
			if strings.HasSuffix(pat, "/") {
				if strings.HasPrefix(src, pat) {
					t.Errorf(".dockerignore: pattern %q excludes shipped COPY source %s", pat, src)
				}
				continue
			}
			if pat == src {
				t.Errorf(".dockerignore: pattern %q excludes shipped COPY source %s", pat, src)
			}
		}
	}
}

// TestVendoredLicenseTextsShip pins that third-party license texts for
// code compiled into a shipped binary travel in the same image: the
// Apache-2.0 cachepb bindings in the factory (and node) binary, and the
// MIT dashboard bundles in the dashboard binary. Redistribution without
// the license text violates Apache-2.0 section 4(a)/MIT, and a licences
// label naming a license whose text is absent misstates the artifact.
func TestVendoredLicenseTextsShip(t *testing.T) {
	apache := "COPY internal/factory/cachepb/LICENSE-APACHE-2.0 /usr/share/licenses/katamaran/LICENSE-APACHE-2.0"
	for _, name := range []string{"Dockerfile", "Dockerfile.factory"} {
		if !strings.Contains(readDockerfile(t, name), apache) {
			t.Errorf("%s: ships the Apache-2.0 cachepb bindings without their license text (%s)", name, apache)
		}
	}
	for _, want := range []string{
		"COPY internal/dashboard/assets/chart-4.5.1.LICENSE.txt /usr/share/licenses/katamaran/chart-4.5.1.LICENSE.txt",
		"COPY internal/dashboard/assets/tailwind-3.4.17.LICENSE.txt /usr/share/licenses/katamaran/tailwind-3.4.17.LICENSE.txt",
	} {
		if !strings.Contains(readDockerfile(t, "Dockerfile.dashboard"), want) {
			t.Errorf("Dockerfile.dashboard: MIT bundle license text not shipped (%s)", want)
		}
	}
}
