package images

import (
	"github.com/maci0/katamaran/internal/testutil"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var (
	golangTagRe = regexp.MustCompile(`golang:(\d+)\.(\d+)(?:\.(\d+))?`)
	goModRe     = regexp.MustCompile(`(?m)^go (\d+)\.(\d+)(?:\.(\d+))?`)
)

func atoiOr0(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// TestBuilderPinsMicroarchAndWorkspace pins the reproducibility env the
// builder stage exports: GOARM64=v8.0 (Go's arm64 default, so an ambient
// GOARM64=v8.3/v9.0 cannot change an arm64 cross-build) and GOWORK=off
// (so an ambient go.work cannot re-resolve modules outside go.mod),
// mirroring GOAMD64=v1 and the Makefile build-% rule. Dropping either
// reopens a verified hash divergence (arm64 builds differ across
// GOARM64 levels; a hostile GOWORK path fails or redirects the build).
// It also pins GOEXPERIMENT= on the `go mod download` step: that step
// populates the module cache the pinned `go build` then reads, so an
// ambient GOEXPERIMENT there re-resolves modules outside go.mod's
// experiment-free defaults (mirrors the build-% rule's GOEXPERIMENT=).
// Likewise GOROOT=/GO111MODULE=/GOFIPS140= everywhere: an ambient
// other-Go GOROOT breaks the build (compile: version mismatch), an
// ambient GO111MODULE=off fails -mod=readonly builds, and an ambient
// GOFIPS140=latest changes the shipped binary's hash (verified), so
// only the builder stdlib may decide any of the three.
func TestBuilderPinsMicroarchAndWorkspace(t *testing.T) {
	for name := range dockerfiles {
		body := readDockerfile(t, name)
		for _, want := range []string{"GOAMD64=v1", "GOARM64=v8.0", "GOWORK=off", "GOENV=off", "GOPROXY=off", "GOSUMDB=off", "GOROOT=", "GO111MODULE=", "GOFIPS140="} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: builder stage does not pin %q (mirrors Makefile build-%%)", name, want)
			}
		}
		for _, line := range strings.Split(body, "\n") {
			for _, pin := range []string{"GOEXPERIMENT=", "GOROOT=", "GO111MODULE=", "GOFIPS140="} {
				if strings.Contains(line, "go mod download") && !strings.Contains(line, pin) {
					t.Errorf("%s: go mod download step must pin %s (mirrors Makefile build-%%): %s", name, pin, strings.TrimSpace(line))
				}
			}
			// `go mod download` has no -mod flag (it exits "flag provided but
			// not defined"); the go.mod/go.sum mismatch check lives on the
			// build step, which must pin -mod=readonly.
			if strings.Contains(line, "go mod download") && strings.Contains(line, "-mod=") {
				t.Errorf("%s: go mod download takes no -mod flag; pin -mod=readonly on go build instead: %s", name, strings.TrimSpace(line))
			}
			if strings.Contains(line, "go build") && !strings.Contains(line, "-mod=readonly") {
				t.Errorf("%s: go build must pin -mod=readonly so a go.mod/go.sum mismatch fails instead of editing (mirrors Makefile build-%%): %s", name, strings.TrimSpace(line))
			}
			// The download step fetches over the network (unlike the
			// GOPROXY=off build step): pin the proxy/sumdb literals and
			// GOPRIVATE=off so an ambient GOPROXY/GOPRIVATE (bare or via
			// a `go env -w` file, hence GOENV=off) cannot redirect the
			// fetch or bypass checksum verification. GOTOOLCHAIN=local
			// stops a toolchain download replacing the pinned compiler.
			if strings.Contains(line, "go mod download") {
				for _, want := range []string{"GOPROXY=https://proxy.golang.org", "GOSUMDB=sum.golang.org", "GOPRIVATE=off", "GOTOOLCHAIN=local", "GOENV=off"} {
					if !strings.Contains(line, want) {
						t.Errorf("%s: go mod download step must pin %q (mirrors Makefile build-%% fetch pins): %s", name, want, strings.TrimSpace(line))
					}
				}
			}
		}
	}
}

// TestBuilderGoNotOlderThanGoMod pins the one drift that breaks builds:
// the Docker builder (GOTOOLCHAIN=local) must be at least go.mod's go
// directive, or go build refuses the module. The builder may run ahead
// (patched stdlib ahead of the directive is the documented release
// pattern, see CHANGELOG), but never behind. The exact-compiler pin
// (Makefile GO_PIN / check-go) is pinned to the builder tags by
// TestGoPinMatchesDockerBuilderTags below; the go.mod floor stays
// lower by design.
func TestBuilderGoNotOlderThanGoMod(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	m := goModRe.FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatal("go.mod has no go directive")
	}
	gMaj, gMin, gPatch := atoiOr0(m[1]), atoiOr0(m[2]), atoiOr0(m[3])
	for name := range dockerfiles {
		bm := golangTagRe.FindStringSubmatch(readDockerfile(t, name))
		if bm == nil {
			t.Errorf("%s: no golang builder tag", name)
			continue
		}
		bMaj, bMin, bPatch := atoiOr0(bm[1]), atoiOr0(bm[2]), atoiOr0(bm[3])
		if bMaj < gMaj || (bMaj == gMaj && (bMin < gMin || (bMin == gMin && bPatch < gPatch))) {
			t.Errorf("%s: builder go %d.%d.%d is older than go.mod go %d.%d.%d; "+
				"GOTOOLCHAIN=local image build would refuse the module",
				name, bMaj, bMin, bPatch, gMaj, gMin, gPatch)
		}
	}
}

var goPinRe = regexp.MustCompile(`(?m)^GO_PIN (?:\?=|:=) (\d+)\.(\d+)\.(\d+)`)

// TestHostileGoEnvPinnedInMakefileAndCI pins the ambient-host-env defence
// that TestBuilderPinsMicroarchAndWorkspace pins for the Docker builders,
// on the other build paths that bypass or precede them: the Makefile's
// exported empty GOROOT=/GO111MODULE=/GOFIPS140= (inherited by check-go,
// vet, test, fuzz, and smoke, and re-pinned on build-%) and the CI
// cross-build job, which invokes go directly. Without the Makefile pin a
// host shell exporting GOROOT=<other-Go>, GO111MODULE=off, or
// GOFIPS140=latest breaks the build or silently changes the shipped
// binary's hash (all three verified locally); without the CI pin the
// same host state could reach darwin/windows vet/build there.
// TestMakefileExportsShipLevelMicroarch pins the instruction-set level the
// gate's test and vet binaries are built for. build-% and every Dockerfile
// builder pin GOAMD64=v1 GOARM64=v8.0 (the shipped level, so an ambient
// GOAMD64=v3 cannot fault the binary on older CPUs), but the Makefile
// previously exported only GOARCH: a hostile ambient GOAMD64=v3 (go env -w
// or shell env) reached `make test`/`make vet` unpinned, so the gate,
// benchmark and fuzz binaries were built and measured on the build
// machine's level while shipped binaries run the baseline. Exporting the
// pins here makes every recipe that builds (vet/test/fuzz/smoke) inherit
// them; a recipe line may still re-pin the same literals explicitly.
func TestMakefileExportsShipLevelMicroarch(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	for _, pin := range []string{"export GOAMD64 := v1", "export GOARM64 := v8.0"} {
		if !strings.Contains(string(raw), pin) {
			t.Errorf("Makefile: does not %q (shipped-level pin inherited by test/vet binaries)", pin)
		}
	}
}

func TestHostileGoEnvPinnedInMakefileAndCI(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	for _, pin := range []string{"export GOROOT :=", "export GO111MODULE :=", "export GOFIPS140 :="} {
		if !strings.Contains(string(raw), pin) {
			t.Errorf("Makefile: does not %q (hostile host-env pin, mirrors Docker builders)", pin)
		}
	}
	ci, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), ".github/workflows/ci.yml"))
	if err != nil {
		t.Fatalf("read ci.yml: %v", err)
	}
	for _, want := range []string{"GOROOT=", "GO111MODULE=", "GOFIPS140="} {
		if !strings.Contains(string(ci), want) {
			t.Errorf("ci.yml cross-build: does not pin %q (mirrors Makefile build-%%)", want)
		}
	}
}

// TestMakefileImageBuildsPullBases pins the reproducibility hazard the
// shipped-image builds shared with the modules builder until now: without
// --pull a stale local copy of a digest-pinned base is reused silently, so
// shipped layers differ by host cache state instead of source. Every
// Makefile image target must pull, mirroring build-minikube-modules.sh;
// the manual podman build in INSTALL.md carries the same flag plus a
// matched --platform/TARGETARCH so a cross-arch binary cannot land in a
// same-arch image.
func TestMakefileImageBuildsPullBases(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	const pullBuild = "$(CE) build --pull --platform=$(IMAGE_PLATFORM)"
	if n := strings.Count(string(raw), pullBuild); n != 4 {
		t.Errorf("Makefile: %q found %d times, want 4 (image/dashboard/mgr/factory must all --pull bases)", pullBuild, n)
	}
	install, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), "docs/INSTALL.md"))
	if err != nil {
		t.Fatalf("read docs/INSTALL.md: %v", err)
	}
	for _, want := range []string{
		"podman build --pull --platform=",
		"--build-arg TARGETARCH=",
	} {
		if !strings.Contains(string(install), want) {
			t.Errorf("docs/INSTALL.md: manual build must contain %q (mirrors make image: pulled base, matched platform/TARGETARCH)", want)
		}
	}
}

// TestGoPinMatchesDockerBuilderTags pins the Makefile exact-compiler check
// (check-go) to the Docker builders: GO_PIN is what make check and build-%
// require on PATH, so a builder bump leaving GO_PIN behind would gate local
// builds on a compiler no image ships. Bump both together; the go.mod floor
// stays lower by design.
func TestGoPinMatchesDockerBuilderTags(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	m := goPinRe.FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatal("Makefile has no GO_PIN pin")
	}
	pMaj, pMin, pPatch := atoiOr0(m[1]), atoiOr0(m[2]), atoiOr0(m[3])
	for name := range dockerfiles {
		bm := golangTagRe.FindStringSubmatch(readDockerfile(t, name))
		if bm == nil {
			t.Errorf("%s: no golang builder tag", name)
			continue
		}
		if atoiOr0(bm[1]) != pMaj || atoiOr0(bm[2]) != pMin || atoiOr0(bm[3]) != pPatch {
			t.Errorf("%s: builder go %s.%s.%s does not match Makefile GO_PIN %d.%d.%d; bump both together", name, bm[1], bm[2], bm[3], pMaj, pMin, pPatch)
		}
	}
}
