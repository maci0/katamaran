.PHONY: all build $(BUILD_TARGETS) check check-node check-race test test-pkg smoke fuzz fuzz-long repro-check image dashboard mgr factory clean vet vuln lint-shell lint-js lint-yaml check-shellcheck check-yamllint check-biome help

# GOTOOLCHAIN=local pins local builds to the installed compiler (go.mod's
# `go` directive fails loud below the required version), matching the
# Dockerfiles instead of inheriting the host's GOTOOLCHAIN: `auto` would
# download a newer toolchain over the network, so what ships would depend
# on the network and the day rather than on the checkout.
export GOTOOLCHAIN := local

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/maci0/katamaran/internal/buildinfo.Version=$(VERSION)

# Every binary is the main package of cmd/<name>/ and lands in bin/<name>, so
# one pattern rule builds them all. Adding a command is one entry in
# BINARIES, and no binary can pick up different build flags than the others.
BINARIES := katamaran katamaran-dashboard katamaran-orchestrator katamaran-mgr \
            katamaran-factory containerd-shim-katamaran-adopted-v2 qmp-hotplug-disk
BUILD_TARGETS := $(addprefix build-,$(BINARIES))

# Default target
all: $(BUILD_TARGETS)

build: build-katamaran

# -buildvcs=false keeps host VCS state out of the binary; -trimpath keeps the
# build directory out. Both are what make two builds byte-identical.
# -mod=readonly makes a build fail rather than silently edit go.mod/go.sum.
# CGO_ENABLED=0 is pinned, not inherited: the default follows the host, and a
# cgo build is a dynamically linked ELF that differs from the static one the
# images ship. -B none and -buildid= are linker flags: the former drops the
# GNU build-id note the linker derives from the Go build ID, the latter
# drops the Go build ID itself. Both otherwise differ on every invocation.
# GOFLAGS= empties any ambient GOFLAGS (a host -tags= change otherwise
# alters the shipped binary invisibly); GOTOOLCHAIN=local stops a newer
# host toolchain silently retooling away from go.mod's go directive,
# matching the Dockerfiles. LC_ALL=C TZ=UTC keep locale/timezone out.
build-%:
	LC_ALL=C TZ=UTC GOFLAGS= GOTOOLCHAIN=local CGO_ENABLED=0 go build -trimpath -buildvcs=false -mod=readonly -ldflags "$(LDFLAGS) -B none -buildid=" -o "bin/$*" "./cmd/$*/"

# Run go vet and gofmt checks (-s also enforces gofmt simplifications).
# gofmt covers every tracked .go file so it stays in sync with `./...`
# even when packages live outside cmd/ and internal/.
vet:
	go vet -composites.whitelist=false ./...
	@set -e; files=$$(git ls-files '*.go'); \
	if [ -z "$$files" ]; then \
		printf 'git ls-files returned no .go files; run from a git checkout\n' >&2; exit 1; fi; \
	unformatted=$$(gofmt -s -l $$files); \
	test -z "$$unformatted" || { printf 'gofmt needed on:\n%s\n' "$$unformatted"; exit 1; }

# Lint every tracked shell script. git ls-files keeps this in sync with the
# tree (same rationale as the gofmt check above) so a script added outside
# scripts/ cannot silently escape analysis.
lint-shell: check-shellcheck
	@set -e; files=$$(git ls-files '*.sh'); \
	if [ -z "$$files" ]; then \
		printf 'git ls-files returned no .sh files; run from a git checkout\n' >&2; exit 1; fi; \
	shellcheck -x --enable=add-default-case,avoid-negated-conditions,avoid-nullary-conditions,deprecate-which,quote-safe-variables,require-double-brackets,useless-use-of-cat $$files

# shellcheck is pinned to 0.9.0 in CI (checksum-verified tarball, not the
# runner's package: diagnostics differ across builds). Locally it comes from
# PATH like biome/yamllint; name the version when missing instead of a bare
# "shellcheck: command not found".
check-shellcheck:
	@command -v shellcheck >/dev/null 2>&1 || { \
		printf 'shellcheck not found on PATH; the shell lint requires 0.9.0 (pinned in CI):\n' >&2; \
		printf '  https://github.com/koalaman/shellcheck/releases/tag/v0.9.0\n' >&2; \
		exit 1; }

# Lint the hand-written dashboard JS, inline in internal/dashboard/index.html
# and in its *.test.cjs harness (biome.json scopes the file set and excludes
# the vendored bundles under internal/dashboard/assets). The overrides in
# biome.json record the downgrades the legacy inline script cannot yet meet
# (brace-less statements warn there, error in the harness); everything else
# runs at error severity. The formatter is off in biome.json: the checked-in
# files predate biome and reformatting them is separate work.
lint-js: check-biome
	biome lint

# biome is the one gate tool no manifest governs: the repo ships no
# package.json, so the linter comes from the local toolchain while CI fetches
# the exact version named in biome.json's $schema. Say so when it is missing
# instead of leaving "biome: command not found" as the only signal.
check-biome:
	@set -e; version=$$(sed -n 's|.*biomejs.dev/schemas/\([^/]*\)/.*|\1|p' biome.json); \
	if [ -z "$$version" ]; then \
		printf 'could not read the pinned biome version from biome.json\n' >&2; exit 1; fi; \
	command -v biome >/dev/null 2>&1 || { \
		printf 'biome not found on PATH; the dashboard lint requires %s:\n' "$$version" >&2; \
		printf '  install @biomejs/biome@%s exactly (CI verifies its tarball hash in .github/actions/lint-js)\n' "$$version" >&2; \
		exit 1; }

# Lint every tracked YAML file: the Kubernetes manifests under deploy/ and
# config/crd/, the Job templates Go embeds, the kind configs and the
# GitHub Actions workflows. git ls-files keeps this in sync with the tree
# (same rationale as the gofmt and shellcheck checks above).
lint-yaml: check-yamllint
	yamllint -c .yamllint --strict $$(git ls-files '*.yml' '*.yaml')

# yamllint is not a Go or Node toolchain, so nothing installs it for us.
# Fail with the install line rather than a bare "yamllint: command not
# found" buried in the target.
check-yamllint:
	@command -v yamllint >/dev/null 2>&1 || { \
		printf 'yamllint not found on PATH; the YAML lint requires 1.38.0 (pinned in CI):\n' >&2; \
		printf '  pipx install --require-hashes \n' >&2; \
		printf '    yamllint==1.38.0 --hash=sha256:fc394a5b3be980a4062607b8fdddc0843f4fa394152b6da21722f5d59013c220 \n' >&2; \
		printf '    pyyaml==6.0.1 --hash=sha256:bfdf460b1736c775f2ba9f6a92bca30bc2095067b8a9d77876d1fad6cc3b4a43 \n' >&2; \
		printf '    pathspec==1.1.1 --hash=sha256:a00ce642f577bf7f473932318056212bc4f8bfdf53128c78bbd5af0b9b20b189\n' >&2; \
		exit 1; }

check:
	go mod verify
	$(MAKE) vet test smoke fuzz lint-shell lint-js lint-yaml all

# Build every binary twice from the same tree and diff the results. Two
# builds of the same source must be byte-identical; a diff means the build
# reads host state (VCS metadata, the build directory, the clock). The
# second pass runs under a different locale and timezone, because neither
# may reach a Go binary. Run this from a differently named checkout as
# well to cover the build-path case that -trimpath handles.
repro-check:
	@set -eu; \
	rm -rf bin .repro-a .repro-b; \
	$(MAKE) -s all; cp -R bin .repro-a; rm -rf bin; \
	LC_ALL=C TZ=UTC $(MAKE) -s all; cp -R bin .repro-b; rm -rf bin; \
	if diff -r .repro-a .repro-b; then \
		echo "reproducible: $(words $(BINARIES)) binaries byte-identical across two builds"; \
	else \
		echo "NOT reproducible: see the diff above" >&2; exit 1; \
	fi; \
	rm -rf .repro-a .repro-b

# Run unit tests with race detector. -v keeps per-test lines (including
# SKIP reasons) in the gate log: a test that skips itself on a missing
# host prerequisite must say so in the output, not pass in silence.
test: check-node check-race
	go test ./... -count=1 -timeout 120s -race -v
	node --test internal/dashboard/*.test.cjs

# Single-package / single-test loop (PKG= required, TEST= optional -run regex):
#   make test-pkg PKG=./internal/qmp/
#   make test-pkg PKG=./internal/qmp/ TEST='^TestNewClient_FullHandshake$$'
test-pkg: check-node check-race
	@test -n "$(PKG)" || { printf 'usage: make test-pkg PKG=./internal/<pkg>/ [TEST=<regex>]\n' >&2; exit 1; }
	go test $(PKG) $(if $(TEST),-run '$(TEST)') -race -count=1 -timeout 120s -v

# -race needs cgo: a C compiler, its headers, and CGO_ENABLED=1. Name the
# missing piece instead of go's "cgo: ... compiler not found" / link errors.
check-race:
	@if [ "$$(go env CGO_ENABLED)" != "1" ]; then \
		printf 'go test -race requires CGO_ENABLED=1 (got %s); set CGO_ENABLED=1 (see docs/TESTING.md prerequisites)\n' "$$(go env CGO_ENABLED)" >&2; exit 1; fi
	@command -v "$$(go env CC)" >/dev/null 2>&1 || { \
		printf 'go test -race requires a C compiler (%s not on PATH); install gcc/clang and C headers\n' "$$(go env CC)" >&2; exit 1; }

# internal/dashboard's asset and form parser tests are Node's built-in test
# runner. Node is the only non-Go toolchain the gate needs, so fail loud
# here rather than at the `node --test` line with a bare "not found".
check-node:
	@command -v node >/dev/null 2>&1 || { \
		printf 'node not found on PATH; the dashboard unit tests require it (see .node-version)\n' >&2; exit 1; }

# Vulnerability scan at the version CI pins (GOVULNCHECK_VERSION in
# ci.yml/release.yml). Deliberately not part of `check`: it needs network
# (vuln DB) and a locally installed binary, so the offline default loop
# stays reproducible. CI runs it as its own step; `make vuln` reproduces it.
GOVULNCHECK_VERSION ?= v1.7.0
vuln:
	@command -v govulncheck >/dev/null 2>&1 || test -x "$$HOME/go/bin/govulncheck" || { \
		printf 'govulncheck not found; CI pins %s:\n' "$(GOVULNCHECK_VERSION)" >&2; \
		printf '  go install golang.org/x/vuln/cmd/govulncheck@617f44b718537dccdea1915395650e0529e3b72e  # %s\n' "$(GOVULNCHECK_VERSION)" >&2; \
		exit 1; }
	@if command -v govulncheck >/dev/null 2>&1; then govulncheck ./...; else "$$HOME/go/bin/govulncheck" ./...; fi

# Run smoke tests (no VMs required)
smoke:
	./scripts/test.sh

# Run fuzz test seed corpus (instant, validates seeds across every package)
fuzz:
	go test ./... -run "^Fuzz" -count=1

# Run actual fuzzing for 30s per target
fuzz-long:
	go test ./internal/qmp/ -fuzz=FuzzResponseUnmarshal -fuzztime=30s
	go test ./internal/qmp/ -fuzz=FuzzClientProtocol -fuzztime=30s
	go test ./internal/qmp/ -fuzz=FuzzBlockJobInfoUnmarshal -fuzztime=30s
	go test ./internal/qmp/ -fuzz=FuzzMigrateInfoUnmarshal -fuzztime=30s
	go test ./internal/qmp/ -fuzz=FuzzErrorFormat -fuzztime=30s
	go test ./internal/qmp/ -fuzz=FuzzArgsSerialization -fuzztime=30s
	go test ./internal/migration/ -fuzz=FuzzFormatQEMUHost -fuzztime=30s
	go test ./internal/migration/ -fuzz=FuzzParseCmdlineBytes -fuzztime=30s
	go test ./internal/migration/ -fuzz=FuzzFindSrcSandboxDir -fuzztime=30s
	go test ./internal/migration/ -fuzz=FuzzParsePodRef -fuzztime=30s
	go test ./internal/migration/ -fuzz=FuzzTransformCmdline -fuzztime=30s
	go test ./internal/factory/ -fuzz=FuzzWatcherScanMeta -fuzztime=30s
	go test ./internal/orchestrator/ -fuzz=FuzzValidateSafeArgValue -fuzztime=30s
	go test ./internal/orchestrator/ -fuzz=FuzzParseProgressFields -fuzztime=30s
	go test ./internal/orchestrator/ -fuzz=FuzzParseInt64 -fuzztime=30s
	go test ./internal/orchestrator/ -fuzz=FuzzPhaseFromMarker -fuzztime=30s
	go test ./internal/controller/ -fuzz=FuzzSpecToRequest -fuzztime=30s
	go test ./internal/dashboard/ -fuzz=FuzzSplitTarget -fuzztime=30s
	go test ./internal/dashboard/ -fuzz=FuzzValidTargetPort -fuzztime=30s
	go test ./internal/dashboard/ -fuzz=FuzzValidFormValue -fuzztime=30s
	go test ./cmd/katamaran-orchestrator/ -fuzz=FuzzReadRequest -fuzztime=30s
	go test ./cmd/katamaran-mgr/ -fuzz=FuzzHandleAdmit -fuzztime=30s
	go test ./cmd/containerd-shim-katamaran-adopted-v2/ -fuzz=FuzzValidAdoptedSandboxID -fuzztime=30s
	go test ./cmd/containerd-shim-katamaran-adopted-v2/ -fuzz=FuzzDecodeAdoptedSandboxID -fuzztime=30s

CE ?= $(shell command -v podman 2>/dev/null || echo docker)
GOARCH ?= $(shell go env GOARCH)

# Build the katamaran container image
image:
	$(CE) build --build-arg VERSION=$(VERSION) --build-arg TARGETARCH=$(GOARCH) -t localhost/katamaran:dev .
	$(CE) save localhost/katamaran:dev -o katamaran.tar.tmp && mv katamaran.tar.tmp katamaran.tar

# Build the dashboard container image
dashboard:
	$(CE) build --build-arg VERSION=$(VERSION) --build-arg TARGETARCH=$(GOARCH) -t localhost/katamaran-dashboard:dev -f Dockerfile.dashboard .
	$(CE) save localhost/katamaran-dashboard:dev -o dashboard.tar.tmp && mv dashboard.tar.tmp dashboard.tar

# Build the Migration controller container image
mgr:
	$(CE) build --build-arg VERSION=$(VERSION) --build-arg TARGETARCH=$(GOARCH) -t localhost/katamaran-mgr:dev -f Dockerfile.mgr .
	$(CE) save localhost/katamaran-mgr:dev -o mgr.tar.tmp && mv mgr.tar.tmp mgr.tar

# Build the VM factory server container image
factory:
	$(CE) build --build-arg VERSION=$(VERSION) --build-arg TARGETARCH=$(GOARCH) -t localhost/katamaran-factory:dev -f Dockerfile.factory .
	$(CE) save localhost/katamaran-factory:dev -o factory.tar.tmp && mv factory.tar.tmp factory.tar

# Remove build artifacts
clean:
	rm -rf bin/ .repro-a .repro-b
	rm -f katamaran.tar dashboard.tar mgr.tar factory.tar *.tar.tmp coverage.out *_cover.out

# Show available targets
help:
	@echo "Usage: make [target]"
	@echo ""
	@echo "Targets:"
	@echo "  all                 Build all binaries"
	@echo "  build               Build bin/katamaran"
	@echo "  build-<name>        Build bin/<name> from cmd/<name> (one of: $(BINARIES))"
	@echo "  check               Verify modules, run local checks, build all binaries"
	@echo "  repro-check         Build everything twice and diff the binaries"
	@echo "  test                Run unit tests with race detector"
	@echo "  test-pkg            Run one package: make test-pkg PKG=./internal/qmp/ [TEST=<regex>]"
	@echo "  vuln                Run govulncheck at the CI-pinned version (not in check; needs network)"
	@echo "  smoke               Run smoke tests (no VMs required)"
	@echo "  fuzz                Run fuzz test seed corpus (instant)"
	@echo "  fuzz-long           Run actual fuzzing for 30s per target"
	@echo "  vet                 Run go vet and gofmt checks"
	@echo "  lint-shell          Run shellcheck over every tracked .sh file"
	@echo "  lint-js             Run biome over the hand-written dashboard JS"
	@echo "  lint-yaml           Run yamllint over every tracked .yml/.yaml file"
	@echo "  image               Build katamaran container image"
	@echo "  dashboard           Build dashboard container image"
	@echo "  mgr                 Build katamaran-mgr container image"
	@echo "  factory             Build katamaran-factory container image"
	@echo "  clean               Remove build artifacts"
