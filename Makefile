.PHONY: all build $(BUILD_TARGETS) check check-node check-race check-go doctor setup test test-pkg smoke fuzz fuzz-long repro-check image dashboard mgr factory clean vet fmt cross-check vuln lint-shell lint-js lint-yaml check-shellcheck check-yamllint check-biome help

# GOTOOLCHAIN=local pins local builds to the installed compiler (go.mod's
# `go` directive fails loud below the required version), matching the
# Dockerfiles instead of inheriting the host's GOTOOLCHAIN: `auto` would
# download a newer toolchain over the network, so what ships would depend
# on the network and the day rather than on the checkout.
export GOTOOLCHAIN := local
# Empty GOFLAGS/GOEXPERIMENT + GOWORK=off exported here (not just on the
# build-% recipe line): every other go invocation this Makefile drives
# (vet/test/fuzz/fuzz-long) must also ignore a hostile host GOFLAGS
# (-tags=... changes which files compile), a `go env -w` file, an ambient
# go.work, or a bogus GOEXPERIMENT (which otherwise fails the gate).
# Exporting makes the pins reach sub-makes (check's loop, repro-check's
# second pass) and shell recipes alike; build-% re-pins them per-command.
export GOFLAGS :=
export GOEXPERIMENT :=
export GOWORK := off
# GOROOT=/GO111MODULE=/GOFIPS140= exported empty likewise, so the go
# binary on PATH (pinned by check-go/GO_PIN) finds its own root, resolves
# modules (ambient GO111MODULE=off fails -mod=readonly builds), and does
# not silently flip the shipped binary into/out of FIPS mode (ambient
# GOFIPS140=latest changes the hash verified above): only the Dockerfile
# builder's stdlib may decide, never the host shell.
export GOROOT :=
export GO111MODULE :=
export GOFIPS140 :=
# GOPROXY/GOSUMDB/GOPRIVATE pinned here too: the recipes below pin
# GOFLAGS=/GOENV=off/GOWORK=off/GOEXPERIMENT= per-command, but a bare
# `go mod verify` (check) or a future unpinned recipe would otherwise
# fetch modules from an ambient GOPROXY/GOPRIVATE (GOPRIVATE also
# bypasses sumdb) instead of failing offline from the warm cache.
# Exporting off matches build-%; `make setup` (the documented cache
# warmer) pins the fetch literals per-command instead of inheriting
# ambient GOPROXY/GOPRIVATE, so a fresh clone warms the cache exactly
# as CI's verify step fetches it.
export GOPROXY := off
export GOSUMDB := off
export GOPRIVATE := off

# go.mod's `go` directive is a floor, not the toolchain: two hosts both
# satisfying it (1.26.12 vs the Dockerfiles' 1.27.5) produce different
# binaries from the same source, so pin the exact compiler too — GO_PIN
# must match the golang:X.Y.Z tag in every Dockerfile (toolchain_test.go
# enforces not-older; check-go enforces exact). CI's setup-go steps pin
# go-version to GO_PIN (not go-version-file: go.mod floor), so CI, local
# check-go, and the images all run the identical compiler; repro-check
# still only proves same-host determinism. GOTOOLCHAIN=local above makes
# check-go fail loud rather than download the pinned toolchain instead.
GO_PIN := 1.27.5
check-go:
	@actual=$$(go env GOVERSION | sed 's/^go//'); \
	if [ "$$actual" != "$(GO_PIN)" ]; then \
		printf 'go version mismatch: PATH has go%s, the build pins go%s (golang:%s in the Dockerfiles; go.mod requires only %s):\n' "$$actual" "$(GO_PIN)" "$(GO_PIN)" "$$(sed -n 's/^go //p' go.mod)" >&2; \
		printf '  install go%s exactly, or bump GO_PIN in the Makefile and every Dockerfile together\n' "$(GO_PIN)" >&2; exit 1; fi
# GOENV=off: an empty GOFLAGS= in the build-% recipe does not stop the go
# command from reading $GOENV (the per-user `go env -w` file), so a host
# GOFLAGS=-tags=... there would still alter the shipped binary. Off makes
# the build read no host go-env file at all, matching the Dockerfiles.
export GOENV := off

# GOARCH ?= below (near the image targets) defaults to `go env GOARCH`
# for the image targets' TARGETARCH. Hoist it here and export it so
# build-% can pass GOARCH=$(GOARCH) explicitly: an ambient GOARCH=arm64
# on an amd64 host would otherwise silently cross-build bin/ (and an
# ambient GOOS=darwin would silently ship a Mach-O). `make build-x
# GOARCH=arm64` and an ambient GOARCH both still work as explicit make
# inputs. GOOS is pinned empty (= host default) in build-%; there is no
# cross-OS local build.
export GOARCH ?= $(shell go env GOARCH)
# Shipped microarchitecture levels, exported likewise: build-% re-pins the
# same literals per-command, but vet/test/fuzz/smoke build without them, so
# an ambient GOAMD64=v3/GOARM64=v9.0 (shell env or `go env -w`) otherwise
# builds the gate's test binaries for the build machine's CPU while the
# shipped binaries run GOAMD64=v1/GOARM64=v8.0. Pinning here makes every
# go invocation inherit the shipped level; `make build-x GOARCH=arm64`
# still selects the target arch (GOARM64 applies only to arm64 builds).
export GOAMD64 := v1
export GOARM64 := v8.0

# SOURCE_DATE_EPOCH: commit time, else epoch 0 (same derivation the image
# targets and CI/release use). Exported so every recipe inherits it, and
# pinned per-command in build-%/cross-check like the Dockerfiles' ENV:
# Go honors it for embedded timestamps, so an ambient/host-clock value
# must not reach a shipped binary. Defined here, not near the image
# targets, because build-% (above them) reads it at expansion time.
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct 2>/dev/null || echo 0)
export SOURCE_DATE_EPOCH

# SOURCE_DATE_EPOCH: commit time, else epoch 0 (same derivation the image
# targets and CI/release use). Exported so every recipe inherits it, and
# pinned per-command in build-%/cross-check like the Dockerfiles' ENV:
# Go honors it for embedded timestamps, so an ambient/host-clock value
# must not reach a shipped binary. Defined here, not near the image
# targets, because build-% (above them) reads it at expansion time.
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct 2>/dev/null || echo 0)
export SOURCE_DATE_EPOCH

# SOURCE_DATE_EPOCH: commit time, else epoch 0 (same derivation the image
# targets and CI/release use). Exported so every recipe inherits it, and
# pinned per-command in build-%/cross-check like the Dockerfiles' ENV:
# Go honors it for embedded timestamps, so an ambient/host-clock value
# must not reach a shipped binary. Defined here, not near the image
# targets, because build-% (above them) reads it at expansion time.
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct 2>/dev/null || echo 0)
export SOURCE_DATE_EPOCH

# SOURCE_DATE_EPOCH: commit time, else epoch 0 (same derivation the image
# targets and CI/release use). Exported so every recipe inherits it, and
# pinned per-command in build-%/cross-check like the Dockerfiles' ENV:
# Go honors it for embedded timestamps, so an ambient/host-clock value
# must not reach a shipped binary. Defined here, not near the image
# targets, because build-% (above them) reads it at expansion time.
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct 2>/dev/null || echo 0)
export SOURCE_DATE_EPOCH

# SOURCE_DATE_EPOCH: commit time, else epoch 0 (same derivation the image
# targets and CI/release use). Exported so every recipe inherits it, and
# pinned per-command in build-%/cross-check like the Dockerfiles' ENV:
# Go honors it for embedded timestamps, so an ambient/host-clock value
# must not reach a shipped binary. Defined here, not near the image
# targets, because build-% (above them) reads it at expansion time.
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct 2>/dev/null || echo 0)
export SOURCE_DATE_EPOCH

# No --dirty: the version stamp must not change when a tracked file is
# edited between two builds of the same commit, or the same source
# produces different binaries. -buildvcs=false already keeps VCS state
# out; --dirty would reintroduce it through ldflags. --exact-match keeps
# the stamp a pure function of the commit: only a tag pointing exactly
# at HEAD stamps the binary (the release case, matching release.yml's
# VERSION=$(github.ref_name)); every other commit stamps the in-tree
# buildinfo.Version default, so `git describe --tags --always` cannot
# mint a different binary when a later tag is fetched between builds of
# the same commit (describe distance to v0.9.0 changes, exact-match
# does not). VERSION remains overridable (`make build-x VERSION=v1`).
VERSION ?= $(shell git describe --tags --exact-match 2>/dev/null || grep '^var Version =' internal/buildinfo/buildinfo.go | cut -d'"' -f2)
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
# GOFLAGS= empties any ambient GOFLAGS and GOENV=off (exported above)
# stops the go command reading the per-user go-env file behind it (a
# host -tags= change otherwise alters the shipped binary invisibly);
# GOTOOLCHAIN=local stops a newer
# host toolchain silently retooling away from go.mod's go directive,
# matching the Dockerfiles. LC_ALL=C TZ=UTC keep locale/timezone out.
# GOOS= (empty = host default) and GOARCH=$(GOARCH) (exported above,
# defaulting to `go env GOARCH`) pin the target so an ambient GOOS=darwin
# cannot silently ship a foreign-OS binary into bin/, while
# `make build-x GOARCH=arm64` still works as an explicit make input.
# GOAMD64=v1 is the Go default micro-
# architecture level for amd64 so an ambient GOAMD64=v3 cannot change the
# shipped instruction set. GOARM64=v8.0 is the Go default micro-architecture
# level for arm64 (verified: GOARM64= and GOARM64=v8.0 hash identically)
# so an ambient GOARM64=v8.3/v9.0 cannot change an arm64 cross-build
# (`make build-x GOARCH=arm64`), and GOWORK=off ignores any ambient
# go.work (an explicit GOWORK path or a parent workspace otherwise
# re-resolves modules outside go.mod). GOEXPERIMENT= empties any
# ambient experiment, GOENV=off ignores the host's `go env -w` file, and
# GOPROXY=off/GOSUMDB=off fail loud instead of fetching a module the
# readonly build should never need (cache hits stay offline).
# GOROOT=/GO111MODULE=/GOFIPS140= (exported empty above, re-pinned here)
# stop an ambient other-Go root, GOPATH-mode module resolution, or FIPS
# mode from the host shell reaching the shipped binary. SDE is the commit
# time (derived above, exported): Go honors SOURCE_DATE_EPOCH for embedded
# timestamps (e.g. runtime debug timestamps), so pin it here rather than
# inheriting the host clock/`date` output of two builds at different times.
build-%: check-go
	@LC_ALL=C TZ=UTC GOFLAGS= GOTOOLCHAIN=local GOENV=off GOWORK=off GOPROXY=off GOSUMDB=off GOEXPERIMENT= GOROOT= GO111MODULE= GOFIPS140= GOOS= GOARCH=$(GOARCH) GOAMD64=v1 GOARM64=v8.0 SOURCE_DATE_EPOCH=$(SOURCE_DATE_EPOCH) CGO_ENABLED=0 go build -trimpath -buildvcs=false -mod=readonly -ldflags "$(LDFLAGS) -B none -buildid=" -o "bin/$*" "./cmd/$*/" || { \
		printf 'build failed; on a fresh clone the module cache may be empty (GOPROXY=off above never fetches):\n' >&2; \
		printf '  make setup        # populate the cache (pinned fetch env), then re-run make\n' >&2; \
		printf '  make doctor       # check every pinned tool/toolchain version at once\n' >&2; \
		exit 1; }

# Run go vet and gofmt checks (-s also enforces gofmt simplifications).
# gofmt covers every tracked .go file so it stays in sync with `./...`
# even when packages live outside cmd/ and internal/.
# -stdversion=true is default-on but pinned explicitly so a future vet
# default change cannot silently narrow the gate; verified clean.
vet: check-go
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go vet -composites.whitelist=false -stdversion=true ./...
	@set -e; files=$$(git ls-files '*.go'); \
	if [ -z "$$files" ]; then \
		printf 'git ls-files returned no .go files; run from a git checkout\n' >&2; exit 1; fi; \
	unformatted=$$(gofmt -s -l $$files); \
	test -z "$$unformatted" || { printf 'gofmt needed on (run `make fmt`):\n%s\n' "$$unformatted"; exit 1; }

# Fix-it counterpart to vet's gofmt check: rewrite every tracked .go file
# in place with the same gofmt -s vet enforces. `make vet` still only
# reports; this target is the documented way to apply the fix instead of
# re-deriving the file list by hand.
fmt: check-go
	@set -e; files=$$(git ls-files '*.go'); \
	if [ -z "$$files" ]; then \
		printf 'git ls-files returned no .go files; run from a git checkout\n' >&2; exit 1; fi; \
	gofmt -s -w $$files

# Lint every tracked shell script. git ls-files keeps this in sync with the
# tree (same rationale as the gofmt check above) so a script added outside
# scripts/ cannot silently escape analysis. -S style pins the severity floor
# explicitly (shellcheck's default already reports style and below, but a
# config-file or alias change must not silently narrow the gate); the
# optional checks the tree passes are enabled (prefer-local,
# check-unassigned-catch, avoid-printf, add-default-case verified
# clean), require-variable-braces (SC2250) excluded as style-only noise.
lint-shell: check-shellcheck
	@set -e; files=$$(git ls-files '*.sh'); \
	if [ -z "$$files" ]; then \
		printf 'git ls-files returned no .sh files; run from a git checkout\n' >&2; exit 1; fi; \
	shellcheck -x -S style --enable=avoid-negated-conditions,avoid-nullary-conditions,deprecate-which,quote-safe-variables,require-double-brackets,useless-use-of-cat,prefer-local,check-unassigned-catch,avoid-printf,add-default-case $$files

# shellcheck is pinned to 0.9.0 in CI (checksum-verified tarball, not the
# runner's package: diagnostics differ across builds). Locally it comes from
# PATH like biome/yamllint; name the version when missing instead of a bare
# "shellcheck: command not found", and fail loud on a version mismatch for
# the same reason CI pins it: diagnostics differ across shellcheck builds.
check-shellcheck:
	@command -v shellcheck >/dev/null 2>&1 || { \
		printf 'shellcheck not found on PATH; the shell lint requires 0.9.0 (pinned in CI):\n' >&2; \
		printf '  https://github.com/koalaman/shellcheck/releases/tag/v0.9.0\n' >&2; \
		exit 1; }
	@actual=$$(shellcheck --version | sed -n 's/^version: //p'); \
	if [ "$$actual" != "0.9.0" ]; then \
		printf 'shellcheck version mismatch: PATH has %s, the gate requires 0.9.0 (pinned in CI):\n' "$$actual" >&2; \
		printf '  https://github.com/koalaman/shellcheck/releases/tag/v0.9.0\n' >&2; exit 1; fi

# Lint the hand-written dashboard JS, inline in internal/dashboard/index.html
# and in its *.test.cjs harness (biome.json scopes the file set and excludes
# the vendored bundles under internal/dashboard/assets). Everything runs
# at error severity, brace-less statements included; the one override off
# is noImportantStyles in the inline script, whose single !important is
# the prefers-reduced-motion transition guard (removing it would let
# transitions override the reduced-motion rule). The formatter (biome.json, matched to the harness's
# existing style) gates index.test.cjs only: the inline script in index.html
# predates biome and reformatting it is separate work. `make lint-js
# WRITE=1` applies the formatter instead of only checking.
lint-js: check-biome
	biome lint --error-on-warnings
	biome format $(if $(WRITE),--write) internal/dashboard/index.test.cjs

# biome is the one gate tool no manifest governs: the repo ships no
# package.json, so the linter comes from the local toolchain while CI fetches
# the exact version named in biome.json's $schema. Say so when it is missing
# instead of leaving "biome: command not found" as the only signal, and fail
# loud on a mismatch so local lint runs the version CI runs.
check-biome:
	@set -e; version=$$(sed -n 's|.*biomejs.dev/schemas/\([^/]*\)/.*|\1|p' biome.json); \
	if [ -z "$$version" ]; then \
		printf 'could not read the pinned biome version from biome.json\n' >&2; exit 1; fi; \
	command -v biome >/dev/null 2>&1 || { \
		printf 'biome not found on PATH; the dashboard lint requires %s:\n' "$$version" >&2; \
		printf '  install @biomejs/biome@%s exactly (CI verifies its tarball hash in .github/actions/lint-js)\n' "$$version" >&2; \
		exit 1; }; \
	actual=$$(biome --version | sed -n 's/.*Version: //p'); \
	if [ "$$actual" != "$$version" ]; then \
		printf 'biome version mismatch: PATH has %s, biome.json $schema pins %s; install the pinned version:\n' "$$actual" "$$version" >&2; \
		printf '  npx --yes --ignore-scripts "@biomejs/biome@%s" lint   # CI also verifies tarball sha512 hashes\n' "$$version" >&2; exit 1; fi

# Lint every tracked YAML file: the Kubernetes manifests under deploy/ and
# config/crd/, the Job templates Go embeds, the kind configs and the
# GitHub Actions workflows. git ls-files keeps this in sync with the tree
# (same rationale as the gofmt and shellcheck checks above).
lint-yaml: check-yamllint
	yamllint -c .yamllint --strict $$(git ls-files '*.yml' '*.yaml')

# yamllint is not a Go or Node toolchain, so nothing installs it for us.
# Fail with the install line rather than a bare "yamllint: command not
# found" buried in the target, and fail loud on a version mismatch for
# the same reason CI pins it (a runner bump must not flip the gate).
check-yamllint:
	@command -v yamllint >/dev/null 2>&1 || { \
		printf 'yamllint not found on PATH; the YAML lint requires 1.38.0 (pinned in CI):\n' >&2; \
		printf '  in a venv: pip install --require-hashes -r <file> with these lines in <file>:\n' >&2; \
		printf '    yamllint==1.38.0 --hash=sha256:fc394a5b3be980a4062607b8fdddc0843f4fa394152b6da21722f5d59013c220 \n' >&2; \
		printf '    pyyaml==6.0.1 --hash=sha256:bfdf460b1736c775f2ba9f6a92bca30bc2095067b8a9d77876d1fad6cc3b4a43 \n' >&2; \
		printf '    pathspec==1.1.1 --hash=sha256:a00ce642f577bf7f473932318056212bc4f8bfdf53128c78bbd5af0b9b20b189\n' >&2; \
		exit 1; }
	@actual=$$(yamllint --version | sed -n 's/^yamllint //p'); \
	if [ "$$actual" != "1.38.0" ]; then \
		printf 'yamllint version mismatch: PATH has %s, the gate requires 1.38.0 (pinned in CI):\n' "$$actual" >&2; \
		printf '  reinstall it in a venv with pip install --require-hashes; run make check-yamllint without yamllint on PATH for the hashed lines\n' >&2; exit 1; fi

# Print each step's elapsed seconds so a slow gate step is visible in the
# log instead of inferred from job totals. Timing only: steps still run in
# the same order and the first failure still stops the gate (set -e). The
# loop also serializes steps under `make -j check`: smoke builds and moves
# bin/katamaran while `all` writes bin/, so overlapping steps race there.
# A failed step must also print its line (with FAILED and the exit code):
# with bare `$(MAKE) $$step` under set -e the printf after it never runs
# on failure, so the slowest/failing step -- the one the timing exists
# for -- is the only step with no recorded time.
check: check-go
	@set -e; \
	start=$$(date +%s); \
	if GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go mod verify; then rc=0; else rc=$$?; fi; \
	if [ $$rc -ne 0 ]; then printf 'check: %s FAILED after %ss (exit %s)\n' "go mod verify" "$$(( $$(date +%s) - start ))" "$$rc" >&2; exit $$rc; fi; \
	printf 'check: %s took %ss\n' "go mod verify" "$$(( $$(date +%s) - start ))" >&2; \
	for step in vet test smoke fuzz lint-shell lint-js lint-yaml all; do \
		start=$$(date +%s); \
		if $(MAKE) $$step; then rc=0; else rc=$$?; fi; \
		if [ $$rc -ne 0 ]; then printf 'check: %s FAILED after %ss (exit %s)\n' "$$step" "$$(( $$(date +%s) - start ))" "$$rc" >&2; exit $$rc; fi; \
		printf 'check: %s took %ss\n' "$$step" "$$(( $$(date +%s) - start ))" >&2; \
	done

# Preflight for a fresh clone: report EVERY missing or mismatched pinned
# tool at once, instead of make check failing on one tool deep into the
# run (after the race test suite) at a time. Read-only: installs nothing,
# changes no machine state. Reuses the per-tool check-* targets' rules by
# calling them and collecting exit codes; the version strings printed by
# those targets are the actionable fix hints. A failure here means the
# matching lint/test target will fail the same way. check-go is in the
# loop so doctor enforces the exact GO_PIN check-go requires, not just
# go.mod's floor: check-go owns the go presence + version message, so
# the old inline `go version` probe (which printed `ok` for any compiler
# satisfying the floor, e.g. go1.26.12 on a go1.27.5-pinned tree) is gone.
doctor:
	@status=0; \
	for t in check-go check-node check-race check-shellcheck check-yamllint check-biome; do \
		if out=$$($(MAKE) -s $$t 2>&1); then \
			printf 'ok      %s\n' "$$t"; \
		else \
			printf 'MISSING %s\n' "$$t"; \
			printf '%s\n' "$$out" | sed 's/^/        /'; \
			status=1; \
		fi; \
	done; \
	if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then \
		printf 'ok      git work tree (vet/lint targets list files via git ls-files)\n'; \
	else \
		printf 'MISSING git work tree; vet/lint targets need git ls-files -- run from a git checkout\n'; status=1; \
	fi; \
	modcache=$$(GOTOOLCHAIN=local GOENV=off GOWORK=off GOFLAGS= go env GOMODCACHE 2>/dev/null); \
	if [ -n "$$modcache" ] && [ -d "$$modcache/k8s.io" ]; then \
		printf 'ok      module cache populated (%s)\n' "$$modcache"; \
	else \
		printf 'note    cold module cache (%s): run `make setup` once (builds are GOPROXY=off and never fetch)\n' "$$modcache"; \
	fi; \
	if [ $$status -ne 0 ]; then \
		printf 'doctor: missing prerequisite(s) above; fix them, then re-run `make doctor` (see docs/TESTING.md)\n' >&2; \
		exit 1; \
	fi; \
	printf 'doctor: all prerequisites present\n'

# One-command bootstrap for a fresh clone: warm the module cache with
# the pinned fetch env (mirrors CI verify / Dockerfile `go mod download`),
# then `make check` works offline (builds/tests are GOPROXY=off). Wraps
# the fetch only: installs no pinned tools (node/biome/yamllint/shellcheck
# stay on PATH; `make doctor` names each missing one). `make check` does
# not call this: the gate must fail loud on a cold cache, not fetch.
setup: check-go
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=https://proxy.golang.org,direct GOSUMDB=sum.golang.org GOPRIVATE=off GOTOOLCHAIN=local go mod download
	@$(MAKE) -s doctor

# Build every binary twice from the same tree and diff the results. Two
# builds of the same source must be byte-identical; a diff means the build
# reads host state (VCS metadata, the build directory, the clock). The
# second pass runs under a different locale (en_US.UTF-8), timezone
# (Pacific/Kiritimati, UTC+14), and ambient Go target
# (GOOS/GOAMD64/GOARM64/GOWORK), because none of them may reach a Go
# binary: build-% pins LC_ALL=C TZ=UTC GOOS= GOAMD64=v1 GOARM64=v8.0
# GOWORK=off GOROOT= GO111MODULE= GOFIPS140=, so the hostile second pass must still produce the
# identical bytes. (Locale/TZ are passed to the sub-make, which build-%
# overrides per-command, so a future build-% that stops pinning them is
# caught here instead of passing on two identical environments.) It also
# runs with a hostile GOENV file (GOFLAGS=-tags=) the build must ignore
# via GOENV=off, and a hostile GOWORK path the build must ignore via
# GOWORK=off. Run this checkout as well to cover the build-path case
# that -trimpath handles. The second pass therefore runs from a copy of
# the tree at a different path (.repro-tree-b): building it in place
# would leave -trimpath's path stripping unverified, since both passes
# share the module path. The copy is the git-selected file set
# (`git ls-files --cached --others --exclude-standard`), not a tar of
# `.`: ignored host state (.minikube-build trees, out/, *.log, .env*)
# never enters the second tree, so a dirty dev checkout cannot make
# the copy itself host-dependent (or copy secrets into it). Non-git
# source tarballs/exports have no file set to select; there the copy
# falls back to the tar of `.` path below. -buildvcs=false means
# neither pass reads the other input.
# GOFLAGS=-tags= in the hostile GOENV file must likewise not reach the
# second pass. VERSION is passed to the second pass explicitly: the
# copy has no .git, so its Makefile would otherwise re-derive VERSION
# from the buildinfo fallback and, at an exact-tag commit, stamp a
# different version than the first pass (tag) -- a false NOT
# reproducible. The tree tar is normalized (--sort=name, mtime/owner/group
# pinned to the epoch/root) so readdir order, checkout mtimes, and the
# builder uid/gid cannot change what the second pass extracts; without
# it the copy itself is host-state, even though only the binaries diff.
repro-check:
	@set -eu; \
	rm -rf bin .repro-a .repro-b .repro-tree-b .repro-goenv .repro-tree.tar; \
	$(MAKE) -s all; cp -R bin .repro-a; rm -rf bin; \
	printf 'GOFLAGS=-tags=reproprobe\n' > .repro-goenv; \
	mkdir .repro-tree-b; \
	if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then \
		git ls-files -z --cached --others --exclude-standard | tar --sort=name --mtime='@0' --owner=0 --group=0 --numeric-owner --null --files-from - -cf .repro-tree.tar && tar --no-same-owner -xf .repro-tree.tar -C .repro-tree-b && rm -f .repro-tree.tar; \
	else \
		tar --sort=name --mtime='@0' --owner=0 --group=0 --numeric-owner --exclude=.git --exclude=bin --exclude=.repro-a --exclude=.repro-b --exclude=.repro-tree-b --exclude=.repro-goenv --exclude='*.tar' --exclude=.repro-tree.tar --exclude='.minikube-build' --exclude='out' --exclude='.env*' -cf .repro-tree.tar . && tar --no-same-owner -xf .repro-tree.tar -C .repro-tree-b && rm -f .repro-tree.tar; \
	fi; \
	LC_ALL=en_US.UTF-8 TZ=Pacific/Kiritimati GOOS=darwin GOAMD64=v3 GOARM64=v9.0 GOROOT=/nonexistent-reprohost GO111MODULE=off GOFIPS140=latest GOWORK=$(CURDIR)/.repro-goenv GOENV=$(CURDIR)/.repro-goenv $(MAKE) -s -C .repro-tree-b VERSION=$(VERSION) all; cp -R .repro-tree-b/bin .repro-b; rm -rf bin .repro-tree-b; \
	if diff -r .repro-a .repro-b; then \
		echo "reproducible: $(words $(BINARIES)) binaries byte-identical across two builds (second from a different path)"; \
	else \
		echo "NOT reproducible: see the diff above" >&2; exit 1; \
	fi; \
	rm -rf .repro-a .repro-b .repro-goenv

# Run unit tests with race detector. -v keeps per-test lines (including
# SKIP reasons) in the gate log: a test that skips itself on a missing
# host prerequisite must say so in the output, not pass in silence.
# The count makes the skip total a gate line, not a detail to hunt for
# in a full log: "test: N skipped" prints even when N=0, preceded by the
# matching --- SKIP lines so the total and its reasons read together.
# The Node harness glob must match at least one file: an unmatched
# literal glob runs zero tests and node exits 0, so a renamed harness
# would pass green having run nothing (same rationale as fuzz seeds).
test: check-go check-node check-race
	@set -e; \
	if GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./... -count=1 -timeout 120s -race -v > .gate-test.log 2>&1; then rc=0; else rc=1; fi; \
	cat .gate-test.log; \
	skipped=$$(grep -c -- '--- SKIP' .gate-test.log || true); \
	printf 'test: %s skipped (grep: --- SKIP in .gate-test.log)\n' "$$skipped"; \
	if [ "$$skipped" -gt 0 ]; then grep -- '--- SKIP' .gate-test.log; fi; \
	rm -f .gate-test.log; \
	test $$rc -eq 0
	@set -e; \
	ls internal/dashboard/*.test.cjs >/dev/null 2>&1 || { \
		printf 'test: no dashboard node tests matched internal/dashboard/*.test.cjs (harness renamed or moved?)\n' >&2; exit 1; }; \
	node --test internal/dashboard/*.test.cjs

# Single-package / single-test loop (PKG= required, TEST= optional -run regex):
#   make test-pkg PKG=./internal/qmp/
#   make test-pkg PKG=./internal/qmp/ TEST='^TestNewClient_FullHandshake$$'
# Pure-Go by design: no check-node. The dashboard *.test.cjs harness runs
# only under `make test`; gating test-pkg on Node blocked every Go-only
# edit on a machine without the pinned Node.
# TEST= must match at least one test: `go test -run` exits 0 on a pattern
# that matched nothing, so a typo'd/renamed test would pass green having
# run nothing. Fail loud instead (same rationale as `make fuzz`'s seed
# count): capture to a log, grep for a RUN line, and fail naming TEST=
# when the count is zero. PKG= without ./ (e.g. internal/qmp) also fails
# go's own resolution loudly today; the usage line shows the ./ form.
test-pkg: check-go check-race
	@test -n "$(PKG)" || { printf 'usage: make test-pkg PKG=./internal/<pkg>/ [TEST=<regex>]\n' >&2; exit 1; }
	@set -e; \
	if GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test $(PKG) $(if $(TEST),-run '$(TEST)') -race -count=1 -timeout 120s -v > .gate-test-pkg.log 2>&1; then rc=0; else rc=1; fi; \
	cat .gate-test-pkg.log; \
	skipped=$$(grep -c -- '--- SKIP' .gate-test-pkg.log || true); \
	printf 'test-pkg: %s skipped (grep: --- SKIP in .gate-test-pkg.log)\n' "$$skipped"; \
	if [ "$$skipped" -gt 0 ]; then grep -- '--- SKIP' .gate-test-pkg.log; fi; \
	if [ -n "$(TEST)" ]; then \
		matched=$$(grep -c -- '=== RUN' .gate-test-pkg.log || true); \
		if [ "$$matched" -eq 0 ]; then \
			printf 'test-pkg: TEST=%s matched no tests in $(PKG) (check the name/regex; end-anchor needs $$ in Make)\n' '$(TEST)' >&2; \
			rm -f .gate-test-pkg.log; exit 1; \
		fi; \
	fi; \
	rm -f .gate-test-pkg.log; \
	test $$rc -eq 0

# -race needs cgo: a C compiler, its headers, and CGO_ENABLED=1. Name the
# missing piece instead of go's "cgo: ... compiler not found" / link errors.
# CC may carry flags ("gcc -pipe", ccache setups): only its first word is
# the executable to look up -- `command -v "gcc -pipe"` finds nothing and
# false-fails a working compiler.
check-race:
	@if [ "$$(go env CGO_ENABLED)" != "1" ]; then \
		printf 'go test -race requires CGO_ENABLED=1 (got %s); set CGO_ENABLED=1 (see docs/TESTING.md prerequisites)\n' "$$(go env CGO_ENABLED)" >&2; exit 1; fi
	@cc=$$(go env CC); cc=$${cc%% *}; \
	command -v "$$cc" >/dev/null 2>&1 || { \
		printf 'go test -race requires a C compiler (%s not on PATH; CC=%s); install gcc/clang and C headers\n' "$$cc" "$$(go env CC)" >&2; exit 1; }

# internal/dashboard's asset and form parser tests are Node's built-in test
# runner. Node is the only non-Go toolchain the gate needs, so fail loud
# here rather than at the `node --test` line with a bare "not found".
# The version is pinned too: .node-version is the single source of truth
# CI reads (setup-node composite), so a host running a different Node
# must say so here instead of silently testing on the wrong runtime.
# .node-version may carry a leading `v` (v26.10.0) while `node --version`
# always prints one, so compare exact strings and fail loud on mismatch.
check-node:
	@command -v node >/dev/null 2>&1 || { \
		printf 'node not found on PATH; the dashboard unit tests require it (see .node-version)\n' >&2; exit 1; }
	@pinned=$$(cat .node-version); actual=$$(node --version); \
	if [ "$$pinned" != "$$actual" ]; then \
		printf 'node version mismatch: PATH has %s, .node-version pins %s; install the pinned version (see .node-version)\n' "$$actual" "$$pinned" >&2; exit 1; fi

# Vulnerability scan at the version CI pins (GOVULNCHECK_VERSION in
# ci.yml/release.yml). Deliberately not part of `check`: it needs network
# (vuln DB) and a locally installed binary, so the offline default loop
# stays reproducible. CI runs it as its own step; `make vuln` reproduces it.
# The installed binary's version is verified before scanning, mirroring
# .github/actions/govulncheck: a stale or wrong govulncheck on PATH would
# otherwise scan at a different vuln-DB vintage than CI and pass green.
GOVULNCHECK_VERSION := v1.7.0
vuln:
	@if command -v govulncheck >/dev/null 2>&1; then bin=govulncheck; \
	elif test -x "$$(go env GOPATH)/bin/govulncheck"; then bin="$$(go env GOPATH)/bin/govulncheck"; \
	else \
		printf 'govulncheck not found; CI pins %s:\n' "$(GOVULNCHECK_VERSION)" >&2; \
		printf '  go install golang.org/x/vuln/cmd/govulncheck@617f44b718537dccdea1915395650e0529e3b72e  # %s\n' "$(GOVULNCHECK_VERSION)" >&2; \
		exit 1; fi; \
	installed=$$($$bin --version 2>&1); \
	case "$$installed" in \
		*"govulncheck@$(GOVULNCHECK_VERSION)"*) ;; \
		*) printf 'govulncheck version mismatch: %s (want govulncheck@%s)\n' "$$installed" "$(GOVULNCHECK_VERSION)" >&2; \
		   printf '  go install golang.org/x/vuln/cmd/govulncheck@617f44b718537dccdea1915395650e0529e3b72e  # %s\n' "$(GOVULNCHECK_VERSION)" >&2; \
		   exit 1 ;; \
	esac; \
	$$bin ./...

# Run smoke tests (no VMs required). test.sh moves bin/katamaran into its
# scratch dir; rebuild it afterwards so the loop leaves the tree as it
# found it and the next `make` is not a surprising rebuild-only surprise.
# The rebuild must not swallow its failure silently (`|| true` + dropped
# output hid a broken rebuild behind a green smoke run): show output and
# say so, but stay best-effort so a rebuild hiccup a passing smoke run
# already proved impossible to attribute to the tree does not fail it.
smoke: check-go
	./scripts/test.sh
	@$(MAKE) -s build-katamaran || printf 'smoke: warning: rebuilding bin/katamaran after smoke failed (bin/katamaran may be stale; `make build-katamaran` shows the error)\n' >&2

# Cross-build + vet the dev-host targets CI checks (darwin/windows): the
# runtime is Linux-only, but a unix syscall leaking into shared code would
# break the darwin dev loop in silence. Mirrors the cross-build job in
# .github/workflows/ci.yml exactly (fetch literals and GOROOT=/GO111MODULE=/
# GOFIPS140= included, so an ambient GO111MODULE=off or other-Go GOROOT
# cannot make local cross-check pass where CI fails); build output goes
# to the build cache, never bin/, so it cannot clobber the Linux binaries.
cross-check: check-go
	@set -e; \
	for target in darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do \
		printf 'cross-check: %s build\n' "$$target"; \
		LC_ALL=C TZ=UTC GOOS="$${target%%/*}" GOARCH="$${target##*/}" GOAMD64=v1 GOARM64=v8.0 SOURCE_DATE_EPOCH=$(SOURCE_DATE_EPOCH) CGO_ENABLED=0 GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local GOROOT= GO111MODULE= GOFIPS140= go build -trimpath -buildvcs=false -mod=readonly ./cmd/... ./internal/...; \
		printf 'cross-check: %s vet\n' "$$target"; \
		LC_ALL=C TZ=UTC GOOS="$${target%%/*}" GOARCH="$${target##*/}" GOAMD64=v1 GOARM64=v8.0 SOURCE_DATE_EPOCH=$(SOURCE_DATE_EPOCH) CGO_ENABLED=0 GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local GOROOT= GO111MODULE= GOFIPS140= go vet -composites.whitelist=false -stdversion=true ./...; \
	done

# Run fuzz test seed corpus (instant, validates seeds across every package)
# -v keeps per-seed lines where a job could save them, and the count line
# makes the corpus size visible: go test exits 0 on a pattern that matched
# no test, so a renamed Fuzz target would silently drop out of the
# per-push corpus (TestFuzzLongRunsOnSchedule pins the count in CI).
# The count greps every seed line (--- PASS: Fuzz.../seed#N), not only
# targets, so it grows with the corpus; zero means nothing ran.
fuzz: check-go
	@set -e; \
	if GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./... -run "^Fuzz" -count=1 -v > .gate-fuzz.log 2>&1; then rc=0; else rc=1; fi; \
	cat .gate-fuzz.log; \
	seeds=$$(grep -c -- '--- PASS: Fuzz' .gate-fuzz.log || true); \
	printf 'fuzz: %s fuzz seed cases passed (grep: --- PASS: Fuzz in .gate-fuzz.log)\n' "$$seeds"; \
	rm -f .gate-fuzz.log; \
	test $$rc -eq 0 -a "$$seeds" -gt 0

# Run actual fuzzing for 30s per target. Each target is its own
# prerequisite so `make -j4 fuzz-long` runs four targets at a time instead
# of 44 serial 30s runs (~22 min wall). Targets write only their own
# testdata/fuzz/<name>/ corpus on a crasher, so parallel targets never
# share an output path. Serial `make fuzz-long` still runs every target
# exactly once; -j only overlaps them. (44 targets)
FUZZ_LONG_TARGETS := fuzz-qmp-ResponseUnmarshal fuzz-qmp-ClientProtocol \
	fuzz-qmp-BlockJobInfoUnmarshal fuzz-qmp-MigrateInfoUnmarshal \
	fuzz-qmp-ErrorFormat fuzz-qmp-ArgsSerialization \
	fuzz-migration-FormatQEMUHost fuzz-migration-ParseCmdlineBytes \
	fuzz-migration-FindSrcSandboxDir fuzz-migration-ParsePodRef \
	fuzz-migration-TransformCmdline fuzz-migration-EmitVMConfigFrom \
	fuzz-migration-RecordSandboxMatches fuzz-migration-ScanPodLogMarkers \
	fuzz-migration-DecodePodLogVMConfigMarkers fuzz-hotplug-HasBlockdev \
	fuzz-factory-WatcherScanMeta \
	fuzz-orchestrator-ValidateSafeArgValue fuzz-orchestrator-ParseProgressFields \
	fuzz-orchestrator-ParseInt64 fuzz-orchestrator-PhaseFromMarker fuzz-orchestrator-RenderJobs \
	fuzz-controller-SpecToRequest fuzz-controller-ShouldDenyPodCreate \
	fuzz-dashboard-SplitTarget \
	fuzz-dashboard-ValidTargetPort fuzz-dashboard-ValidFormValue \
	fuzz-dashboard-HandleMigrate fuzz-dashboard-HandleStatus \
	fuzz-dashboard-HandleLoadgenStart fuzz-dashboard-HandleLoadgenStartTarget \
	fuzz-dashboard-BlockedTargetIP fuzz-dashboard-CSRFAndRequestID fuzz-dashboard-HandleStopsAndLists \
	fuzz-sandboxpersist-FindSandboxPersist fuzz-orchestratorcmd-ReadRequest \
	fuzz-mgr-HandleAdmit fuzz-shim-ValidAdoptedSandboxID \
	fuzz-shim-DecodeAdoptedSandboxID fuzz-clispec-TakeOutputAndGate \
	fuzz-logging-TruncateUTF8Prefix fuzz-migrationmeta-MigrationMetaWriteRead \
	fuzz-migcontract-MigcontractValidators fuzz-httpserve-PromLabelValue

.PHONY: $(FUZZ_LONG_TARGETS)
fuzz-long: $(FUZZ_LONG_TARGETS)

fuzz-qmp-ResponseUnmarshal:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/qmp/ -fuzz=FuzzResponseUnmarshal -fuzztime=30s
fuzz-qmp-ClientProtocol:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/qmp/ -fuzz=FuzzClientProtocol -fuzztime=30s
fuzz-qmp-BlockJobInfoUnmarshal:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/qmp/ -fuzz=FuzzBlockJobInfoUnmarshal -fuzztime=30s
fuzz-qmp-MigrateInfoUnmarshal:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/qmp/ -fuzz=FuzzMigrateInfoUnmarshal -fuzztime=30s
fuzz-qmp-ErrorFormat:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/qmp/ -fuzz=FuzzErrorFormat -fuzztime=30s
fuzz-qmp-ArgsSerialization:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/qmp/ -fuzz=FuzzArgsSerialization -fuzztime=30s
fuzz-migration-FormatQEMUHost:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/migration/ -fuzz=FuzzFormatQEMUHost -fuzztime=30s
fuzz-migration-ParseCmdlineBytes:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/migration/ -fuzz=FuzzParseCmdlineBytes -fuzztime=30s
fuzz-migration-FindSrcSandboxDir:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/migration/ -fuzz=FuzzFindSrcSandboxDir -fuzztime=30s
fuzz-migration-ParsePodRef:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/migration/ -fuzz=FuzzParsePodRef -fuzztime=30s
fuzz-migration-TransformCmdline:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/migration/ -fuzz=FuzzTransformCmdline -fuzztime=30s
fuzz-migration-EmitVMConfigFrom:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/migration/ -fuzz=FuzzEmitVMConfigFrom -fuzztime=30s
fuzz-migration-RecordSandboxMatches:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/migration/ -fuzz=FuzzRecordSandboxMatches -fuzztime=30s
fuzz-migration-ScanPodLogMarkers:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/migration/ -fuzz=FuzzScanPodLogMarkers -fuzztime=30s
fuzz-migration-DecodePodLogVMConfigMarkers:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/migration/ -fuzz=FuzzDecodePodLogVMConfigMarkers -fuzztime=30s
fuzz-hotplug-HasBlockdev:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/hotplug/ -fuzz=FuzzHasBlockdev -fuzztime=30s
fuzz-factory-WatcherScanMeta:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/factory/ -fuzz=FuzzWatcherScanMeta -fuzztime=30s
fuzz-orchestrator-ValidateSafeArgValue:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/orchestrator/ -fuzz=FuzzValidateSafeArgValue -fuzztime=30s
fuzz-orchestrator-ParseProgressFields:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/orchestrator/ -fuzz=FuzzParseProgressFields -fuzztime=30s
fuzz-orchestrator-ParseInt64:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/orchestrator/ -fuzz=FuzzParseInt64 -fuzztime=30s
fuzz-orchestrator-PhaseFromMarker:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/orchestrator/ -fuzz=FuzzPhaseFromMarker -fuzztime=30s
fuzz-orchestrator-RenderJobs:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/orchestrator/ -fuzz=FuzzRenderJobs -fuzztime=30s
fuzz-controller-SpecToRequest:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/controller/ -fuzz=FuzzSpecToRequest -fuzztime=30s
fuzz-controller-ShouldDenyPodCreate:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/controller/ -fuzz=FuzzShouldDenyPodCreate -fuzztime=30s
fuzz-dashboard-SplitTarget:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/dashboard/ -fuzz=FuzzSplitTarget -fuzztime=30s
fuzz-dashboard-ValidTargetPort:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/dashboard/ -fuzz=FuzzValidTargetPort -fuzztime=30s
fuzz-dashboard-ValidFormValue:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/dashboard/ -fuzz=FuzzValidFormValue -fuzztime=30s
fuzz-dashboard-HandleMigrate:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/dashboard/ -fuzz=FuzzHandleMigrate -fuzztime=30s
fuzz-dashboard-HandleStatus:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/dashboard/ -fuzz=FuzzHandleStatus -fuzztime=30s
fuzz-dashboard-HandleLoadgenStart:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/dashboard/ -fuzz=FuzzHandleLoadgenStart -fuzztime=30s
fuzz-dashboard-HandleLoadgenStartTarget:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/dashboard/ -fuzz=FuzzHandleLoadgenStartTarget -fuzztime=30s
fuzz-dashboard-BlockedTargetIP:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/dashboard/ -fuzz=FuzzBlockedTargetIP -fuzztime=30s
fuzz-sandboxpersist-FindSandboxPersist:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/sandboxpersist/ -fuzz=FuzzFindSandboxPersist -fuzztime=30s
fuzz-orchestratorcmd-ReadRequest:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./cmd/katamaran-orchestrator/ -fuzz=FuzzReadRequest -fuzztime=30s
fuzz-mgr-HandleAdmit:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/mgr/ -fuzz=FuzzHandleAdmit -fuzztime=30s
fuzz-shim-ValidAdoptedSandboxID:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./cmd/containerd-shim-katamaran-adopted-v2/ -fuzz=FuzzValidAdoptedSandboxID -fuzztime=30s
fuzz-shim-DecodeAdoptedSandboxID:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./cmd/containerd-shim-katamaran-adopted-v2/ -fuzz=FuzzDecodeAdoptedSandboxID -fuzztime=30s
fuzz-dashboard-CSRFAndRequestID:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/dashboard/ -fuzz=FuzzCSRFAndRequestID -fuzztime=30s
fuzz-dashboard-HandleStopsAndLists:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/dashboard/ -fuzz=FuzzHandleStopsAndLists -fuzztime=30s
fuzz-clispec-TakeOutputAndGate:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/clispec/ -fuzz=FuzzTakeOutputAndGate -fuzztime=30s
fuzz-logging-TruncateUTF8Prefix:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/logging/ -fuzz=FuzzTruncateUTF8Prefix -fuzztime=30s
fuzz-migrationmeta-MigrationMetaWriteRead:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/migrationmeta/ -fuzz=FuzzMigrationMetaWriteRead -fuzztime=30s
fuzz-migcontract-MigcontractValidators:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/migcontract/ -fuzz=FuzzMigcontractValidators -fuzztime=30s
fuzz-httpserve-PromLabelValue:
	GOFLAGS= GOENV=off GOWORK=off GOEXPERIMENT= GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local go test ./internal/httpserve/ -fuzz=FuzzPromLabelValue -fuzztime=30s

CE ?= $(shell command -v podman 2>/dev/null || echo docker)
# GOARCH is declared and exported at the top of this file (see the
# build-% pin comment); do not redeclare it here or the two defaults
# can disagree (image targets below read $(GOARCH) as TARGETARCH).
# SOURCE_DATE_EPOCH defaults to the commit time (CI/release derive it the
# same way) so a local `make image` stamps the same layer timestamps a
# rebuild of this commit would, instead of the build clock. SOURCE_DATE_EPOCH
# is a build input, so `make image SOURCE_DATE_EPOCH=0` still works. The
# definition itself lives near GO_PIN at the top (build-% pins it too).
export SOURCE_DATE_EPOCH
# OCI label provenance for the image targets below: REVISION is the git
# commit, CREATED is the same SOURCE_DATE_EPOCH above rendered RFC3339
# (never the build clock), so two builds of one commit stamp identical
# labels and the values never reach the binary bytes.
REVISION ?= $(shell git rev-parse HEAD 2>/dev/null || echo "")
CREATED ?= $(shell date -u -d "@$(SOURCE_DATE_EPOCH)" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -r "$(SOURCE_DATE_EPOCH)" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || echo "")
# --platform must name $(GOARCH) too: TARGETARCH only sets the binary's
# GOARCH, so without it `make image GOARCH=arm64` on an amd64 host builds
# an arm64 binary into an amd64 image (exec format error, found only when
# the tar is loaded). The images are linux-only; cross-OS local image
# builds are not supported (build-% pins GOOS empty the same way).
# --pull on every image build: without it a stale local copy of a
# digest-pinned base is reused silently (same hazard the modules
# builder already guards), so the shipped layers can differ by host
# cache state instead of by source.
IMAGE_PLATFORM := linux/$(GOARCH)

# Build the katamaran container image
image:
	$(CE) build --pull --platform=$(IMAGE_PLATFORM) --build-arg VERSION=$(VERSION) --build-arg REVISION=$(REVISION) --build-arg CREATED=$(CREATED) --build-arg TARGETARCH=$(GOARCH) --build-arg SOURCE_DATE_EPOCH=$(SOURCE_DATE_EPOCH) -t localhost/katamaran:dev .
	$(CE) save localhost/katamaran:dev -o katamaran.tar.tmp && mv katamaran.tar.tmp katamaran.tar

# Build the dashboard container image
dashboard:
	$(CE) build --pull --platform=$(IMAGE_PLATFORM) --build-arg VERSION=$(VERSION) --build-arg REVISION=$(REVISION) --build-arg CREATED=$(CREATED) --build-arg TARGETARCH=$(GOARCH) --build-arg SOURCE_DATE_EPOCH=$(SOURCE_DATE_EPOCH) -t localhost/katamaran-dashboard:dev -f Dockerfile.dashboard .
	$(CE) save localhost/katamaran-dashboard:dev -o dashboard.tar.tmp && mv dashboard.tar.tmp dashboard.tar

# Build the Migration controller container image
mgr:
	$(CE) build --pull --platform=$(IMAGE_PLATFORM) --build-arg VERSION=$(VERSION) --build-arg REVISION=$(REVISION) --build-arg CREATED=$(CREATED) --build-arg TARGETARCH=$(GOARCH) --build-arg SOURCE_DATE_EPOCH=$(SOURCE_DATE_EPOCH) -t localhost/katamaran-mgr:dev -f Dockerfile.mgr .
	$(CE) save localhost/katamaran-mgr:dev -o mgr.tar.tmp && mv mgr.tar.tmp mgr.tar

# Build the VM factory server container image
factory:
	$(CE) build --pull --platform=$(IMAGE_PLATFORM) --build-arg VERSION=$(VERSION) --build-arg REVISION=$(REVISION) --build-arg CREATED=$(CREATED) --build-arg TARGETARCH=$(GOARCH) --build-arg SOURCE_DATE_EPOCH=$(SOURCE_DATE_EPOCH) -t localhost/katamaran-factory:dev -f Dockerfile.factory .
	$(CE) save localhost/katamaran-factory:dev -o factory.tar.tmp && mv factory.tar.tmp factory.tar

# Remove build artifacts
clean:
	rm -rf bin/ .repro-a .repro-b .repro-tree-b .repro-goenv
	rm -f katamaran.tar dashboard.tar mgr.tar factory.tar *.tar.tmp coverage.out *_cover.out .repro-tree.tar

# Show available targets
help:
	@echo "Usage: make [target]"
	@echo ""
	@echo "Targets:"
	@echo "  all                 Build all binaries"
	@echo "  build               Build bin/katamaran"
	@echo "  build-<name>        Build bin/<name> from cmd/<name> (one of: $(BINARIES))"
	@echo "  check               Verify modules, run local checks, build all binaries"
	@echo "  doctor              Preflight: report every missing/mismatched pinned tool at once (fresh clones)"
	@echo "  setup               Warm module cache (pinned fetch env), then doctor (fresh clones)"
	@echo "  repro-check         Build everything twice and diff the binaries"
	@echo "  test                Run unit tests with race detector"
	@echo "  test-pkg            Run one package: make test-pkg PKG=./internal/qmp/ [TEST=<regex>]"
	@echo "  vuln                Run govulncheck at the CI-pinned version (not in check; needs network)"
	@echo "  smoke               Run smoke tests (no VMs required)"
	@echo "  fuzz                Run fuzz test seed corpus (instant)"
	@echo "  fuzz-long           Run actual fuzzing for 30s per target"
	@echo "  vet                 Run go vet and gofmt checks"
	@echo "  fmt                 Rewrite tracked .go files with gofmt -s (vet fix-it)"
	@echo "  cross-check         Build+vet darwin/windows dev-host targets (CI cross-build job)"
	@echo "  lint-shell          Run shellcheck over every tracked .sh file"
	@echo "  lint-js             Run biome over the hand-written dashboard JS (WRITE=1 formats in place)"
	@echo "  lint-yaml           Run yamllint over every tracked .yml/.yaml file"
	@echo "  image               Build katamaran container image"
	@echo "  dashboard           Build dashboard container image"
	@echo "  mgr                 Build katamaran-mgr container image"
	@echo "  factory             Build katamaran-factory container image"
	@echo "  clean               Remove build artifacts"
