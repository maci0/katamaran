package ciworkflows

import (
	"strings"
	"testing"
)

// TestGoInvocationsPinFetchEnv pins the fetch/toolchain environment on
// every Go invocation outside the Makefile build-% rule: bare
// `go mod verify` (ci/release verify steps), the cross-build job's
// build+vet, the govulncheck install, and the Makefile's own
// vet/test/fuzz recipes and check verify. An ambient GOPROXY/GOPRIVATE
// (or a `go env -w` file) otherwise redirects fetches or bypasses
// sumdb, and ambient GOFLAGS/GOWORK/GOEXPERIMENT change what compiles
// (the hostile second pass in repro-check proves the class for
// build-%). Fetching steps pin the proxy/sumdb literals; offline steps
// pin off. A future bare Go invocation outside build-% fails here
// instead of re-opening the leak.
func TestGoInvocationsPinFetchEnv(t *testing.T) {
	for _, rel := range workflowFiles {
		body := readRepoFile(t, rel)
		for _, line := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.Contains(trimmed, "go build") && !strings.Contains(trimmed, "go vet") && !strings.Contains(trimmed, "go mod verify") && !strings.Contains(trimmed, "go mod download") {
				continue
			}
			if strings.Contains(trimmed, "GOFLAGS=") && strings.Contains(trimmed, "GOENV=off") && strings.Contains(trimmed, "GOTOOLCHAIN=local") && strings.Contains(trimmed, "GOPROXY=https://proxy.golang.org") && strings.Contains(trimmed, "GOSUMDB=sum.golang.org") && strings.Contains(trimmed, "GOPRIVATE=off") {
				continue
			}
			t.Errorf("%s: Go invocation must pin GOFLAGS=/GOENV=off/GOTOOLCHAIN=local/GOPROXY/GOSUMDB/GOPRIVATE (mirrors Makefile build-%%): %s", rel, trimmed)
		}
	}
	govuln := readRepoFile(t, ".github/actions/govulncheck/action.yml")
	for _, want := range []string{"GOPROXY=https://proxy.golang.org", "GOSUMDB=sum.golang.org", "GOPRIVATE=off", "GOTOOLCHAIN=local", "GOENV=off"} {
		if !strings.Contains(govuln, want) {
			t.Errorf("govulncheck action: install must pin %q (ambient GOPROXY/GOPRIVATE must not redirect the fetch or bypass sumdb)", want)
		}
	}
	if strings.Contains(govuln, "${GOPROXY:-") || strings.Contains(govuln, "${GOSUMDB:-") {
		t.Error("govulncheck action: must not honor ambient GOPROXY/GOSUMDB; pin literals")
	}
	makefile := readRepoFile(t, "Makefile")
	for _, want := range []string{"export GOPROXY := off", "export GOSUMDB := off", "export GOPRIVATE := off", "export GOTOOLCHAIN := local"} {
		if !strings.Contains(makefile, want) {
			t.Errorf("Makefile: must export %q so every recipe inherits the fetch/toolchain pins", want)
		}
	}
	for _, line := range strings.Split(makefile, "\n") {
		// Recipe lines only (tab-prefixed, not comments/help/error text
		// mentioning the commands in prose).
		if !strings.HasPrefix(line, "\t") {
			continue
		}
		if strings.Contains(line, "@echo") || strings.Contains(line, "printf") {
			continue
		}
		if !strings.Contains(line, " go vet ") && !strings.Contains(line, " go test ") && !strings.Contains(line, " go mod verify") {
			continue
		}
		if strings.Contains(line, "go build") {
			continue
		}
		for _, want := range []string{"GOFLAGS=", "GOENV=off", "GOWORK=off", "GOEXPERIMENT=", "GOPROXY=off", "GOSUMDB=off", "GOPRIVATE=off", "GOTOOLCHAIN=local"} {
			if !strings.Contains(line, want) {
				t.Errorf("Makefile: vet/test/verify line must pin %q: %s", want, strings.TrimSpace(line))
			}
		}
	}
	for _, want := range []string{"--sort=name", "--mtime='@0'", "--owner=0", "--group=0", "--numeric-owner"} {
		if !strings.Contains(makefile, want) {
			t.Errorf("Makefile repro-check: tree tar must contain %q (normalized copy)", want)
		}
	}
	// The second-pass tree must be the git-selected file set, not a
	// tar of `.`: ignored host state (.minikube-build trees, out/,
	// *.log, .env*) otherwise enters the copy, making the check
	// slow, host-dependent, and a place secrets land. VERSION must
	// be passed explicitly for the same reason the copy has no .git:
	// at an exact-tag commit the copy would re-derive the buildinfo
	// fallback and stamp differently than the first pass.
	for _, want := range []string{"git ls-files -z --cached --others --exclude-standard", "$(MAKE) -s -C .repro-tree-b VERSION=$(VERSION) all"} {
		if !strings.Contains(makefile, want) {
			t.Errorf("Makefile repro-check: must contain %q (git-selected copy + explicit VERSION for the .git-less second pass)", want)
		}
	}
	lintJS := readRepoFile(t, ".github/actions/lint-js/action.yml")
	if !strings.Contains(lintJS, "--registry=https://registry.npmjs.org/") {
		t.Error("lint-js action: npm view must pin --registry=https://registry.npmjs.org/")
	}
	yamllint := readRepoFile(t, ".github/actions/setup-yamllint/action.yml")
	if !strings.Contains(yamllint, "PIP_INDEX_URL=https://pypi.org/simple") || !strings.Contains(yamllint, "--index-url https://pypi.org/simple") {
		t.Error("setup-yamllint action: pipx install must pin PIP_INDEX_URL/--index-url to pypi.org/simple")
	}
}
