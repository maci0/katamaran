// Package ciworkflows holds no code. Its tests pin the pipeline-shape
// invariants the workflows rely on: every external action is pinned by
// full commit SHA, every checkout drops persisted credentials, every
// job carries an explicit timeout and runs under a top-level
// least-privilege permissions block, and the dashboard test runtime
// (Node via .node-version) + pinned analyzers (shellcheck, yamllint,
// biome) are installed before the steps that need them.
//
// The DEPENDABOT/LOCAL development loops need these invariants to hold
// without a live GitHub Actions run to notice a regression: a moved
// tag, a dropped persist-credentials line, or a test job that silently
// lost its Node setup would otherwise only surface on the next CI run
// (or, worse, pass green on the wrong tool version).
package ciworkflows

import (
	"github.com/maci0/katamaran/internal/testutil"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(raw)
}

var workflowFiles = []string{
	".github/workflows/ci.yml",
	".github/workflows/release.yml",
}

// localAction reports whether a uses: reference is a local composite
// action path, which needs no SHA pin.
func localAction(ref string) bool {
	return strings.HasPrefix(ref, "./")
}

// usesRef extracts the action reference from a `uses:` line, tolerating
// the trailing `# vX.Y.Z` version comment yamllint keeps. A leading
// "- " (step list marker) is optional. Non-uses lines return "".
func usesRef(line string) string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "- ")
	if !strings.HasPrefix(trimmed, "uses:") {
		return ""
	}
	fields := strings.Fields(strings.TrimSpace(strings.TrimPrefix(trimmed, "uses:")))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// compositeActionFiles are the local composite actions under
// .github/actions. They run with the same credentials as the calling
// workflow, so their external uses: references need the same SHA pin as
// workflow steps; scanning only the workflows let a composite drift to a
// floating tag unnoticed.
var compositeActionFiles = []string{
	".github/actions/govulncheck/action.yml",
	".github/actions/lint-js/action.yml",
	".github/actions/setup-node/action.yml",
	".github/actions/setup-shellcheck/action.yml",
	".github/actions/setup-yamllint/action.yml",
}

// TestExternalActionsAreSHAPinned pins every non-local uses: reference
// to a full 40-hex commit SHA, in workflows and in local composite
// actions alike.
// TestSetupGoUsesPinnedVersion pins CI's compiler to the exact version
// the Makefile GO_PIN / Docker builders name: go-version-file reads
// go.mod's floor (1.26.12), so CI would run a different compiler than
// the images and than check-go requires, passing green on a toolchain
// that ships nothing. Every setup-go step must pin GO_PIN: counting
// only that at least one does would let a second job drift to the
// go.mod floor (or any other version) while the test stays green.
func TestSetupGoUsesPinnedVersion(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	m := regexp.MustCompile(`(?m)^GO_PIN (?:\?=|:=) (.+)$`).FindStringSubmatch(makefile)
	if m == nil {
		t.Fatal("Makefile has no GO_PIN pin")
	}
	pin := "'" + m[1] + "'"
	for _, rel := range workflowFiles {
		body := readRepoFile(t, rel)
		if strings.Contains(body, "go-version-file:") {
			t.Errorf("%s: setup-go must pin go-version %s, not read go.mod floor", rel, pin)
		}
		steps := strings.Count(body, "actions/setup-go@")
		pinned := strings.Count(body, "go-version: "+pin)
		if steps == 0 {
			t.Errorf("%s: no setup-go step found", rel)
		}
		if pinned != steps {
			t.Errorf("%s: %d setup-go steps but only %d pin go-version %s (Makefile GO_PIN); every job must run the identical compiler", rel, steps, pinned, pin)
		}
		// Every setup-go must pin the exact GO_PIN in the quoted
		// `'X.Y.Z'` form: an unquoted or partial pin (`go-version: 1.27`,
		// `go-version: "1.27.5"`, an unquoted 1.27.5) resolves to whatever
		// the newest patch setup-go knows, so CI would silently run a
		// different compiler than check-go and the Docker builders ship.
		// setup-go semantics: `1.27` floats to the latest 1.27.x
		// available that day, which is exactly the network-date drift
		// GOTOOLCHAIN=local + GO_PIN exist to exclude. (This loop lived
		// in TestToolVersionPinsAgree, where `body`, `rel`, and `pin` do
		// not exist; the package did not compile.)
		for lineNo, line := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "go-version:") && !strings.HasPrefix(trimmed, "go-version: "+pin) {
				t.Errorf("%s:%d: setup-go must pin exactly go-version %s (Makefile GO_PIN), got %q", rel, lineNo+1, pin, trimmed)
			}
		}
	}
}

// TestToolVersionPinsAgree pins the tool versions that are necessarily
// duplicated across the two workflows (and, for govulncheck, the
// Makefile): GOVULNCHECK_VERSION in ci.yml/release.yml/Makefile and
// SHELLCHECK_VERSION plus its per-arch hashes in ci.yml/release.yml.
// Each copy is independently checksummed or version-verified at run
// time, but nothing compared the copies: bumping one workflow's
// shellcheck (or a hash typo in one) would run CI and release on
// different analyzers while both stayed green.
func TestToolVersionPinsAgree(t *testing.T) {
	extract := func(label, body, re string) string {
		m := regexp.MustCompile(re).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("%s: no %s pin", label, re)
		}
		return m[1]
	}
	ci := readRepoFile(t, ".github/workflows/ci.yml")
	rel := readRepoFile(t, ".github/workflows/release.yml")
	mk := readRepoFile(t, "Makefile")

	govulnCI := extract("ci.yml", ci, `(?m)^\s+GOVULNCHECK_VERSION: (\S+)`)
	govulnRel := extract("release.yml", rel, `(?m)^\s+GOVULNCHECK_VERSION: (\S+)`)
	govulnMK := extract("Makefile", mk, `(?m)^GOVULNCHECK_VERSION (?:\?=|:=) (\S+)`)

	if govulnRel != govulnCI || govulnMK != govulnCI {
		t.Errorf("GOVULNCHECK_VERSION drift: ci.yml %s, release.yml %s, Makefile %s; bump all three together", govulnCI, govulnRel, govulnMK)
	}
	// make vuln must verify the installed binary before scanning
	// (mirroring the CI composite), or a local run silently scans at
	// whatever govulncheck happens to be on PATH.
	for _, want := range []string{"govulncheck@$(GOVULNCHECK_VERSION)", "version mismatch"} {
		if !strings.Contains(mk, want) {
			t.Errorf("Makefile vuln target must verify the installed govulncheck version (missing %q)", want)
		}
	}

	for _, key := range []string{"SHELLCHECK_VERSION", "SHELLCHECK_SHA256_X86_64", "SHELLCHECK_SHA256_AARCH64"} {
		re := `(?m)^\s+` + key + `: (\S+)`
		ciVal := extract("ci.yml "+key, ci, re)
		relVal := extract("release.yml "+key, rel, re)
		if ciVal != relVal {
			t.Errorf("%s drift: ci.yml %s, release.yml %s; bump both together", key, ciVal, relVal)
		}
		// The exact-'X.Y.Z' go-version form check lives in
		// TestSetupGoUsesPinnedVersion, which owns `pin`.
	}
}

func TestExternalActionsAreSHAPinned(t *testing.T) {
	for _, rel := range append(append([]string{}, workflowFiles...), compositeActionFiles...) {
		body := readRepoFile(t, rel)
		for lineNo, line := range strings.Split(body, "\n") {
			ref := usesRef(line)
			if ref == "" || localAction(ref) {
				continue
			}
			at := strings.Index(ref, "@")
			if at < 0 {
				t.Errorf("%s:%d: action %q has no @ref pin", rel, lineNo+1, ref)
				continue
			}
			sha := ref[at+1:]
			if len(sha) != 40 || !isHex(sha) {
				t.Errorf("%s:%d: action %q is not pinned to a full commit SHA", rel, lineNo+1, ref)
			}
		}
	}
}

func isHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return len(s) > 0
}

// TestCheckoutsDropCredentials requires persist-credentials: false on
// every checkout step, so a later step cannot reuse the GITHUB_TOKEN
// the checkout left in .git/config.
func TestCheckoutsDropCredentials(t *testing.T) {
	for _, rel := range workflowFiles {
		body := readRepoFile(t, rel)
		checkouts := strings.Count(body, "uses: actions/checkout@")
		drops := strings.Count(body, "persist-credentials: false")
		if checkouts != drops {
			t.Errorf("%s: %d checkouts but %d persist-credentials: false lines", rel, checkouts, drops)
		}
	}
}

// TestTopLevelPermissionsReadOnly requires a top-level permissions:
// block defaulting to contents: read. Job-level blocks may widen
// (release publishing) but the default must stay least-privilege.
func TestTopLevelPermissionsReadOnly(t *testing.T) {
	for _, rel := range workflowFiles {
		body := readRepoFile(t, rel)
		if !regexp.MustCompile(`(?m)^permissions:\s*\n\s+contents:\s*read\s*$`).MatchString(body) {
			t.Errorf("%s: top-level permissions must default to contents: read", rel)
		}
	}
}

// TestEveryJobHasTimeout requires each job to declare timeout-minutes,
// so a wedged step cannot burn the runner's default six-hour ceiling.
// Only the jobs: block is scanned: the `on:` trigger block above it also
// indents keys by two spaces and would overcount.
func TestEveryJobHasTimeout(t *testing.T) {
	jobRe := regexp.MustCompile(`(?m)^  [a-z][a-z0-9-]*:\s*$`)
	for _, rel := range workflowFiles {
		body := readRepoFile(t, rel)
		idx := strings.Index(body, "\njobs:\n")
		if idx < 0 {
			t.Errorf("%s: no jobs: block found", rel)
			continue
		}
		jobsBlock := body[idx:]
		timeouts := strings.Count(jobsBlock, "timeout-minutes:")
		jobCount := len(jobRe.FindAllString(jobsBlock, -1))
		if timeouts < jobCount {
			t.Errorf("%s: %d jobs but only %d timeout-minutes declarations", rel, jobCount, timeouts)
		}
	}
}

// jobBlocks splits a workflow's jobs: block into per-job chunks keyed
// by job id. A job that runs `make test` must install Node via the
// setup-node composite action before that step (checked per job, so a
// setup-node in an earlier job cannot mask a missing one here).
func jobBlocks(body string) map[string]string {
	idx := strings.Index(body, "\njobs:\n")
	if idx < 0 {
		return nil
	}
	blocks := map[string]string{}
	var cur string
	var lines []string
	flush := func() {
		if cur != "" {
			blocks[cur] = strings.Join(lines, "\n")
		}
	}
	jobRe := regexp.MustCompile(`^  ([a-z][a-z0-9-]*):\s*$`)
	for _, line := range strings.Split(body[idx+len("\njobs:\n"):], "\n") {
		if m := jobRe.FindStringSubmatch(line); m != nil {
			flush()
			cur = m[1]
			lines = []string{line}
			continue
		}
		if cur != "" {
			lines = append(lines, line)
		}
	}
	flush()
	return blocks
}

// TestNodeSetupPrecedesTests requires every job that runs `make test`
// to install Node via the setup-node composite action first, so the
// dashboard node tests run on the .node-version-pinned runtime rather
// than the runner's.
func TestNodeSetupPrecedesTests(t *testing.T) {
	for _, rel := range workflowFiles {
		for job, chunk := range jobBlocks(readRepoFile(t, rel)) {
			testAt := strings.Index(chunk, "make test")
			if testAt < 0 {
				continue
			}
			setupAt := strings.Index(chunk, "./.github/actions/setup-node")
			if setupAt < 0 || setupAt > testAt {
				t.Errorf("%s job %q: make test runs without a preceding setup-node step", rel, job)
			}
		}
	}
	if !strings.Contains(readRepoFile(t, ".github/actions/setup-node/action.yml"), "node-version-file: .node-version") {
		t.Errorf("setup-node action must pin Node via node-version-file: .node-version")
	}
}

// TestModuleDownloadPrecedesOfflineGo requires every job that runs an
// offline (GOPROXY=off) Go make target to fetch modules first. setup-go's
// cache misses whenever go.sum changes, and `go mod verify` only checks
// modules already in the cache, so without the download vet/build fail
// with "module lookup disabled by GOPROXY=off".
func TestModuleDownloadPrecedesOfflineGo(t *testing.T) {
	offlineRe := regexp.MustCompile(`make (-j\d+ )?(vet|test|fuzz|fuzz-long|repro-check|smoke)\b`)
	for _, rel := range workflowFiles {
		for job, chunk := range jobBlocks(readRepoFile(t, rel)) {
			loc := offlineRe.FindStringIndex(chunk)
			if loc == nil {
				continue
			}
			downloadAt := strings.Index(chunk, "go mod download")
			if downloadAt < 0 || downloadAt > loc[0] {
				t.Errorf("%s job %q: %q runs without a preceding go mod download step", rel, job, chunk[loc[0]:loc[1]])
			}
		}
	}
}

// TestDockerJobsRunOnHostedRunners keeps image builds off the self-hosted
// sortie runner, which has no Docker daemon by design but advertises the
// ubuntu-24.04 label, so `runs-on: ubuntu-24.04` can land there. Only
// GitHub-hosted runners carry ubuntu-latest.
func TestDockerJobsRunOnHostedRunners(t *testing.T) {
	for _, rel := range workflowFiles {
		for job, chunk := range jobBlocks(readRepoFile(t, rel)) {
			if !strings.Contains(chunk, "docker/setup-buildx-action") {
				continue
			}
			if !strings.Contains(chunk, "\n    runs-on: ubuntu-latest\n") {
				t.Errorf("%s job %q: builds images, so it must run on ubuntu-latest (GitHub-hosted, has Docker)", rel, job)
			}
		}
	}
}

// TestShellcheckIsPinned requires the shellcheck job (CI) and the
// release verify job to install the pinned, checksum-verified binary
// instead of the runner's preinstalled one.
func TestShellcheckIsPinned(t *testing.T) {
	ci := readRepoFile(t, ".github/workflows/ci.yml")
	if !strings.Contains(ci, "SHELLCHECK_VERSION:") || !strings.Contains(ci, "setup-shellcheck") {
		t.Errorf("ci.yml: shellcheck job must pin SHELLCHECK_VERSION and use setup-shellcheck")
	}
	rel := readRepoFile(t, ".github/workflows/release.yml")
	if !strings.Contains(rel, "SHELLCHECK_VERSION:") || !strings.Contains(rel, "setup-shellcheck") {
		t.Errorf("release.yml: verify job must pin SHELLCHECK_VERSION and use setup-shellcheck")
	}
	action := readRepoFile(t, ".github/actions/setup-shellcheck/action.yml")
	if !strings.Contains(action, "sha256sum -c") {
		t.Errorf("setup-shellcheck action must verify the download checksum")
	}
	// The tarball hash differs per arch (x86_64 vs aarch64), so both
	// pins must exist and the action must select by uname -m: a single
	// hardcoded linux.x86_64 download hands an arm64 runner an x86_64
	// binary ("exec format error").
	for _, want := range []string{"SHELLCHECK_SHA256_X86_64", "SHELLCHECK_SHA256_AARCH64", "aarch64"} {
		if !strings.Contains(action, want) {
			t.Errorf("setup-shellcheck action must select the tarball by arch (missing %q)", want)
		}
	}
	if !strings.Contains(action, "linux.${arch}.tar.xz") {
		t.Errorf("setup-shellcheck action must select the arch tarball dynamically, not hardcode x86_64")
	}
	// An empty expected_sha makes the checksum verify nothing; the
	// guard makes a missing pin fail loud before any download.
	if !strings.Contains(action, "missing pinned SHELLCHECK_SHA256_") {
		t.Errorf("setup-shellcheck action must refuse an empty per-arch hash instead of verifying against nothing")
	}
	for _, relf := range workflowFiles {
		body := readRepoFile(t, relf)
		for _, want := range []string{"SHELLCHECK_SHA256_X86_64:", "SHELLCHECK_SHA256_AARCH64:"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: shellcheck job must pin %q", relf, want)
			}
		}
	}
	// A cache hit must not skip verification: the version check must
	// run after (outside) the download-if, on every invocation.
	fiAt := strings.Index(action, "\n        fi\n")
	vmAt := strings.Index(action, "version mismatch")
	if fiAt < 0 || vmAt < 0 || vmAt < fiAt {
		t.Errorf("setup-shellcheck action must verify the cached binary version after the install-if")
	}
}

// TestNoPathFromEnvContext rejects a PATH built from ${{ env.* }}: the
// env context holds only workflow-defined variables, so `${{ env.HOME }}`
// and `${{ env.PATH }}` expand empty and the step loses /usr/bin (the
// shellcheck job's `make lint-shell` failed with "make: command not found").
// Composites add directories through GITHUB_PATH instead.
func TestNoPathFromEnvContext(t *testing.T) {
	bad := regexp.MustCompile(`(?m)^\s*PATH:.*\$\{\{\s*env\.`)
	for _, rel := range append(append([]string{}, workflowFiles...), compositeActionFiles...) {
		if loc := bad.FindStringIndex(readRepoFile(t, rel)); loc != nil {
			t.Errorf("%s: PATH set from the env context, which expands empty; append to GITHUB_PATH instead", rel)
		}
	}
}

// TestSetupNodeHasSinglePin requires exactly one actions/setup-node
// reference across .github, in the setup-node composite: a second pin
// (a direct step in a workflow or in another composite) can drift from
// the composite's on a Dependabot bump and install a different Node
// runtime for the same job.
func TestSetupNodeHasSinglePin(t *testing.T) {
	var refs []string
	for _, rel := range append(append([]string{}, workflowFiles...), compositeActionFiles...) {
		for _, line := range strings.Split(readRepoFile(t, rel), "\n") {
			if ref := usesRef(line); strings.HasPrefix(ref, "actions/setup-node@") {
				refs = append(refs, rel+" "+ref)
			}
		}
	}
	if len(refs) != 1 {
		t.Errorf("want exactly one actions/setup-node pin, got %d: %v", len(refs), refs)
	}
	if len(refs) == 1 && !strings.HasPrefix(refs[0], ".github/actions/setup-node/action.yml ") {
		t.Errorf("the single setup-node pin must live in the setup-node composite, got %s", refs[0])
	}
}

// TestReleaseTagMatchesVersionAndChangelog pins the pre-publish sync gate:
// the verify job must refuse a tag whose buildinfo.Version default or
// CHANGELOG.md section disagrees, before the images job builds or pushes
// anything. Without it the sync lived only in prose (AGENTS.md) and in a
// post-publish extraction step, so a mistagged release could push images
// and only then fail to create the GitHub Release.
func TestReleaseTagMatchesVersionAndChangelog(t *testing.T) {
	rel := readRepoFile(t, ".github/workflows/release.yml")
	for _, want := range []string{"buildinfo.Version", "does not match release tag", "CHANGELOG.md has no"} {
		if !strings.Contains(rel, want) {
			t.Errorf("release.yml: verify job must check tag against buildinfo and CHANGELOG (missing %q)", want)
		}
	}
	verify := jobBlocks(rel)["verify"]
	if verify == "" {
		t.Fatal("release.yml: no verify job found")
	}
	if !strings.Contains(verify, "does not match release tag") {
		t.Error("release.yml: version/changelog sync check must run in verify job (before images)")
	}
}

// TestToolFetchesArePinned requires every non-Go-module tool fetch in CI
// to pin exact versions with integrity checks, so a new transitive release
// (pyyaml/pathspec under yamllint, the biome cli tarball, a moved
// govulncheck tag) cannot change the gate without a commit.
func TestToolFetchesArePinned(t *testing.T) {
	// yamllint installs through the setup-yamllint composite, the single
	// pin site; workflows must use it instead of duplicating the install.
	yamllint := readRepoFile(t, ".github/actions/setup-yamllint/action.yml")
	for _, want := range []string{
		"YAMLLINT_VERSION:",
		"1.38.0",
		"YAMLLINT_PYYAML_VERSION:",
		"6.0.1",
		"YAMLLINT_PATHSPEC_VERSION:",
		"1.1.1",
		"bin/pip\" install --require-hashes",
	} {
		if !strings.Contains(yamllint, want) {
			t.Errorf("setup-yamllint action must pin %q (--require-hashes + exact transitive versions)", want)
		}
	}
	for _, wf := range []string{".github/workflows/ci.yml", ".github/workflows/release.yml"} {
		body := readRepoFile(t, wf)
		if !strings.Contains(body, "uses: ./.github/actions/setup-yamllint") {
			t.Errorf("%s must install yamllint via the setup-yamllint composite", wf)
		}
		if strings.Contains(body, "YAMLLINT_VERSION") || strings.Contains(body, "pip install") {
			t.Errorf("%s must not duplicate the yamllint pin/install; setup-yamllint is the single pin site", wf)
		}
	}
	lintJS := readRepoFile(t, ".github/actions/lint-js/action.yml")
	for _, want := range []string{"sha512-0FabLIjd4M", "cli-linux-x64", "cli-linux-arm64", "--ignore-scripts"} {
		if !strings.Contains(lintJS, want) {
			t.Errorf("lint-js action must verify biome tarballs and use --ignore-scripts (missing %q)", want)
		}
	}
	govuln := readRepoFile(t, ".github/actions/govulncheck/action.yml")
	if !strings.Contains(govuln, "617f44b718537dccdea1915395650e0529e3b72e") {
		t.Errorf("govulncheck action must install the pinned commit for v1.7.0, not the movable tag")
	}
	// Same cache-hit rule as shellcheck: verify after the install-if,
	// so a poisoned/stale cache entry fails instead of scanning.
	gFi := strings.Index(govuln, "\n        fi\n")
	gVm := strings.Index(govuln, "version mismatch")
	if gFi < 0 || gVm < 0 || gVm < gFi {
		t.Errorf("govulncheck action must verify the cached binary version after the install-if")
	}
	// Cache keys for arch-specific binaries must include runner.arch,
	// or an arm64 runner restores an x86_64 shellcheck/govulncheck
	// ("exec format error") to ~/go/bin / ~/.local/bin.
	for _, relf := range workflowFiles {
		for _, line := range strings.Split(readRepoFile(t, relf), "\n") {
			if strings.Contains(line, "key:") && (strings.Contains(line, "shellcheck-") || strings.Contains(line, "govulncheck-")) &&
				!strings.Contains(line, "runner.arch") {
				t.Errorf("%s: tool cache key must include runner.arch: %s", relf, strings.TrimSpace(line))
			}
		}
	}
	// The same binary cached under two different keys (release's
	// shellcheck key carried an extra "-pinned-" segment) never
	// shares its entry across workflows: each workflow pays a cold
	// download and a cache that looks warm in one job is invisible
	// in the other. Every cache key for a given tool must be byte-
	// identical across workflows, verdict line included.
	for _, tool := range []string{"shellcheck", "govulncheck"} {
		var keys []string
		for _, relf := range workflowFiles {
			for _, line := range strings.Split(readRepoFile(t, relf), "\n") {
				t := strings.TrimSpace(line)
				if strings.HasPrefix(t, "key: "+tool+"-") {
					keys = append(keys, t)
				}
			}
		}
		if len(keys) < 2 {
			t.Errorf("%s: want cache keys in both workflows, got %d", tool, len(keys))
			continue
		}
		for _, k := range keys[1:] {
			if k != keys[0] {
				t.Errorf("%s cache key drift: %q vs %q; one key per tool across workflows", tool, keys[0], k)
			}
		}
	}
	// yamllint is cached inside its composite (both callers share the
	// one pin site, so one key suffices): the key must carry
	// runner.arch, the hit must be reported, and the version must be
	// re-verified after the install-if like shellcheck/govulncheck.
	for _, want := range []string{"actions/cache@", "key: yamllint-${{ runner.os }}-${{ runner.arch }}-${{ env.YAMLLINT_VERSION }}", "cache: hit", "cache: miss", "version mismatch"} {
		if !strings.Contains(yamllint, want) {
			t.Errorf("setup-yamllint action must cache + verify yamllint (missing %q)", want)
		}
	}
	yFi := strings.Index(yamllint, "\n        fi\n")
	yVm := strings.Index(yamllint, "version mismatch")
	if yFi < 0 || yVm < 0 || yVm < yFi {
		t.Error("setup-yamllint action must verify the cached binary version after the install-if")
	}
	// The Makefile's check-yamllint install hint duplicates the
	// composite's pins as literals; nothing compared the copies, so
	// a version/hash bump in one file left the other printing a
	// stale (or, for a hash typo, unusable) install line while both
	// stayed green. Pin version + all three hashes to the composite.
	mk := readRepoFile(t, "Makefile")
	extractMK := func(re *regexp.Regexp) string {
		m := re.FindStringSubmatch(mk)
		if m == nil {
			return ""
		}
		return m[1]
	}
	pin := func(label, body, re string) string {
		m := regexp.MustCompile(re).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("%s: no %s pin", label, re)
		}
		return m[1]
	}
	if got, want := extractMK(regexp.MustCompile(`yamllint==([0-9.]+)`)), pin("composite YAMLLINT_VERSION", yamllint, `YAMLLINT_VERSION: "([^"]+)"`); got != want {
		t.Errorf("Makefile yamllint==%s drifted from setup-yamllint YAMLLINT_VERSION %s; bump both together", got, want)
	}
	for _, p := range []struct{ label, mkRe, actRe string }{
		{"yamllint hash", `yamllint==[0-9.]+ --hash=sha256:([0-9a-f]{64})`, `YAMLLINT_SHA256: ([0-9a-f]{64})`},
		{"pyyaml version", `pyyaml==([0-9.]+)`, `YAMLLINT_PYYAML_VERSION: "([^"]+)"`},
		{"pyyaml hash", `pyyaml==[0-9.]+ --hash=sha256:([0-9a-f]{64})`, `YAMLLINT_PYYAML_SHA256: ([0-9a-f]{64})`},
		{"pathspec version", `pathspec==([0-9.]+)`, `YAMLLINT_PATHSPEC_VERSION: "([^"]+)"`},
		{"pathspec hash", `pathspec==[0-9.]+ --hash=sha256:([0-9a-f]{64})`, `YAMLLINT_PATHSPEC_SHA256: ([0-9a-f]{64})`},
	} {
		got := extractMK(regexp.MustCompile(p.mkRe))
		want := pin("composite "+p.label, yamllint, p.actRe)
		if got != want {
			t.Errorf("Makefile %s drift: %s, setup-yamllint pins %s; bump both together", p.label, got, want)
		}
	}
	// A Dependabot docker entry for a directory with no Dockerfile*
	// file never fires (build-minikube-modules.sh writes its builder
	// Dockerfile to a temp dir): pin the inline ubuntu digest here
	// instead, and forbid a dead /scripts entry from returning.
	dep := readRepoFile(t, ".github/dependabot.yml")
	if strings.Contains(dep, "directory: /scripts") {
		t.Error("dependabot.yml: /scripts docker entry can never fire (no Dockerfile* under scripts/); the inline ubuntu pin is covered here")
	}
	mods := readRepoFile(t, "scripts/build-minikube-modules.sh")
	if !regexp.MustCompile(`FROM ubuntu:24\.04@sha256:[0-9a-f]{64} AS toolchain`).MatchString(mods) {
		t.Error("build-minikube-modules.sh: inline ubuntu base must stay digest-pinned (Dependabot cannot bump it)")
	}
	// The Makefile vuln target's install line duplicates the
	// govulncheck commit the composite pins; compare them the same
	// way, or a bump in one leaves `make vuln` installing a stale
	// commit while CI scans at the new one.
	govCommit := regexp.MustCompile(`govulncheck@([0-9a-f]{40})`).FindStringSubmatch(mk)
	govAction := regexp.MustCompile(`GOVULNCHECK_COMMIT="([0-9a-f]{40})"`).FindStringSubmatch(readRepoFile(t, ".github/actions/govulncheck/action.yml"))
	if govCommit == nil || govAction == nil {
		t.Error("govulncheck commit pin missing in Makefile vuln target or govulncheck action")
	} else if govCommit[1] != govAction[1] {
		t.Errorf("govulncheck commit drift: Makefile installs %s, action pins %s; bump both together", govCommit[1], govAction[1])
	}
}

// TestE2EFetchesArePinned requires the e2e/minikube harnesses to pin
// third-party fetches to commits or vendored bytes, so a moved upstream
// tag cannot change what the test cluster runs without a commit.
func TestE2EFetchesArePinned(t *testing.T) {
	e2e := readRepoFile(t, "scripts/e2e.sh")
	for _, want := range []string{
		"251895cd534fcdc797a9fdbb7f289a95b63ea4af",
		"d078019743c5e0194ce965125fc80ef00af0c1661ec9e12396311f1cfec860a2",
		"FLANNEL_MANIFEST_SHA256",
		"ovn_head",
		"KUBERNETES_VERSION",
		"kindest/node:",
		"--kubernetes-version=",
		// The kindest/node tag alone resolves whatever bytes upstream
		// last pushed under it; the digest pins the exact index bytes.
		"KIND_NODE_IMAGE_DIGEST",
		"kindest/node:${KUBERNETES_VERSION}@${KIND_NODE_IMAGE_DIGEST}",
	} {
		if !strings.Contains(e2e, want) {
			t.Errorf("scripts/e2e.sh must pin/hash third-party CNI fetches (missing %q)", want)
		}
	}
	// The digest default must be the pinned index digest for the default
	// tag, not a movable placeholder: kindest/node:v1.37.0's index
	// digest from the kind v0.33.0 release notes.
	e2eDigest := regexp.MustCompile(`KIND_NODE_IMAGE_DIGEST="\$\{KIND_NODE_IMAGE_DIGEST:-sha256:([0-9a-f]{64})\}"`).FindStringSubmatch(e2e)
	if e2eDigest == nil {
		t.Errorf("scripts/e2e.sh: KIND_NODE_IMAGE_DIGEST must default to a full sha256 digest")
	} else if e2eDigest[1] != "a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5" {
		t.Errorf("scripts/e2e.sh: KIND_NODE_IMAGE_DIGEST is sha256:%s, want the kindest/node:v1.37.0 index digest (bump with KUBERNETES_VERSION)", e2eDigest[1])
	}
	iso := readRepoFile(t, "scripts/build-minikube-iso.sh")
	if !strings.Contains(iso, "c93a4cb9311efc66b90d33ea03f75f2c4120e9b0") {
		t.Errorf("scripts/build-minikube-iso.sh must verify the minikube tag resolves to the pinned commit")
	}
	mods := readRepoFile(t, "scripts/build-minikube-modules.sh")
	if !strings.Contains(mods, "aa2d7ca53f704af901f6c33c13e4bb1591886700") {
		t.Errorf("scripts/build-minikube-modules.sh must verify the buildroot tag resolves to the pinned commit")
	}
	// The modules builder build must pull the digest-pinned base and
	// normalize timestamps like the Makefile image targets: without
	// --pull a stale local base/apt layer is reused silently, and
	// without SDE the builder image carries the wall clock.
	for _, want := range []string{"build --pull", "--build-arg SOURCE_DATE_EPOCH=", "ARG SOURCE_DATE_EPOCH=0"} {
		if !strings.Contains(mods, want) {
			t.Errorf("scripts/build-minikube-modules.sh: builder build must contain %q (pulled base + SOURCE_DATE_EPOCH)", want)
		}
	}
	mkt := readRepoFile(t, "scripts/minikube-test.sh")
	for _, want := range []string{"KUBERNETES_VERSION", "--kubernetes-version="} {
		if !strings.Contains(mkt, want) {
			t.Errorf("scripts/minikube-test.sh must pin the cluster Kubernetes version (missing %q)", want)
		}
	}
	// Host minikube binary pin: one version across both harnesses and
	// the ISO source pin, checked at runtime in both harnesses. The
	// binary bundles the node ISO and (e2e minikube path) the Calico
	// manifests, so a presence-only check lets a host upgrade change
	// the cluster with no commit.
	minikubeRe := regexp.MustCompile(`MINIKUBE_VERSION="\$\{MINIKUBE_VERSION:-(v[0-9]+\.[0-9]+\.[0-9]+)\}"`)
	minikubeVersion := ""
	for _, body := range []string{e2e, mkt} {
		m := minikubeRe.FindStringSubmatch(body)
		if m == nil {
			t.Errorf("harness must pin MINIKUBE_VERSION with a full vX.Y.Z default")
			continue
		}
		if minikubeVersion == "" {
			minikubeVersion = m[1]
		} else if m[1] != minikubeVersion {
			t.Errorf("MINIKUBE_VERSION drift: %s, want %s (single version across harnesses)", m[1], minikubeVersion)
		}
		if !strings.Contains(body, "minikube version") || !strings.Contains(body, "version mismatch") {
			t.Errorf("harness must fail loud on a minikube version mismatch")
		}
	}
	if minikubeVersion != "" && !strings.Contains(iso, `MINIKUBE_BRANCH="`+minikubeVersion+`"`) {
		t.Errorf("MINIKUBE_VERSION %s must match MINIKUBE_BRANCH in scripts/build-minikube-iso.sh (bump together)", minikubeVersion)
	}
	// Host kind binary pin: kind generates the cluster config and
	// pulls kindest/node, so a presence-only check let a host upgrade
	// change the kind cluster with no commit. The pin sources the
	// node-image digest above (kind v0.33.0 release notes), so the
	// version literal and the verified digest must stay paired.
	kindRe := regexp.MustCompile(`KIND_VERSION="\$\{KIND_VERSION:-(v[0-9]+\.[0-9]+\.[0-9]+)\}"`)
	km := kindRe.FindStringSubmatch(e2e)
	if km == nil {
		t.Errorf("scripts/e2e.sh: must pin KIND_VERSION with a full vX.Y.Z default (kind provider path)")
	} else if km[1] != "v0.33.0" {
		t.Errorf("scripts/e2e.sh: KIND_VERSION is %s, want v0.33.0 (the release whose notes source KIND_NODE_IMAGE_DIGEST; bump together)", km[1])
	}
	if !strings.Contains(e2e, "kind version") || !strings.Contains(e2e, "kind version mismatch") {
		t.Errorf("scripts/e2e.sh: must fail loud on a kind version mismatch (kind provider path)")
	}
	// Host helm/kubectl pins: helm renders the Kata/Cilium/OVN charts
	// and kubectl drives every apply/wait, so a presence-only check let
	// a host upgrade change rendering or API skew with no commit.
	// kubectl must track the pinned server minor (KUBERNETES_VERSION);
	// helm is pinned to the 3.x line the harness was vetted against.
	helmRe := regexp.MustCompile(`HELM_VERSION="\$\{HELM_VERSION:-(v[0-9]+\.[0-9]+\.[0-9]+)\}"`)
	kubectlRe := regexp.MustCompile(`KUBECTL_VERSION="\$\{KUBECTL_VERSION:-(v[0-9]+\.[0-9]+\.[0-9]+)\}"`)
	helmVersion, kubectlVersion := "", ""
	for _, body := range []string{e2e, mkt} {
		hm := helmRe.FindStringSubmatch(body)
		if hm == nil {
			t.Errorf("harness must pin HELM_VERSION with a full vX.Y.Z default")
		} else if helmVersion == "" {
			helmVersion = hm[1]
		} else if hm[1] != helmVersion {
			t.Errorf("HELM_VERSION drift: %s, want %s (single version across harnesses)", hm[1], helmVersion)
		}
		km2 := kubectlRe.FindStringSubmatch(body)
		if km2 == nil {
			t.Errorf("harness must pin KUBECTL_VERSION with a full vX.Y.Z default")
		} else if kubectlVersion == "" {
			kubectlVersion = km2[1]
		} else if km2[1] != kubectlVersion {
			t.Errorf("KUBECTL_VERSION drift: %s, want %s (single version across harnesses)", km2[1], kubectlVersion)
		}
		if !strings.Contains(body, "helm version") || !strings.Contains(body, "helm version mismatch") {
			t.Errorf("harness must fail loud on a helm version mismatch")
		}
		if !strings.Contains(body, "kubectl version --client") || !strings.Contains(body, "kubectl version mismatch") {
			t.Errorf("harness must fail loud on a kubectl version mismatch")
		}
	}
	if kubectlVersion != "" && !strings.Contains(e2e, `KUBERNETES_VERSION="${KUBERNETES_VERSION:-`+kubectlVersion+`}"`) {
		t.Errorf("KUBECTL_VERSION %s must match KUBERNETES_VERSION in scripts/e2e.sh (bump together)", kubectlVersion)
	}
	// build-minikube-iso.sh must fail loud when no container engine is
	// present (an empty CE otherwise surfaces as a bare make error)
	// and must drive the minikube tree explicitly, not the caller's cwd.
	for _, want := range []string{`make -C "${MINIKUBE_DIR}" buildroot-image`, `make -C "${MINIKUBE_DIR}" out/auto-pause-amd64`, `make -C "${MINIKUBE_DIR}" out/minikube-amd64.iso`} {
		if !strings.Contains(iso, want) {
			t.Errorf("scripts/build-minikube-iso.sh: must contain %q (explicit minikube tree)", want)
		}
	}
	if !strings.Contains(iso, "neither podman nor docker") {
		t.Errorf("scripts/build-minikube-iso.sh: must fail loud naming the missing container engine")
	}
	// Kata chart version is one knob: e2e, minikube-test, and the
	// README quickstart must not drift apart (3.24 vs 3.27 shipped
	// different helm --set shapes and different default config paths).
	kataRe := regexp.MustCompile(`(?:KATA_VERSION|KATA_CHART_VERSION)="([0-9]+\.[0-9]+\.[0-9]+)"`)
	kataVersion := ""
	seen := map[string]bool{}
	for _, wfscript := range []string{"scripts/e2e.sh", "scripts/minikube-test.sh"} {
		body := readRepoFile(t, wfscript)
		for _, m := range kataRe.FindAllStringSubmatch(body, -1) {
			seen[wfscript] = true
			if kataVersion == "" {
				kataVersion = m[1]
			} else if m[1] != kataVersion {
				t.Errorf("Kata chart version drift in %s: %s, want %s (single version across harnesses)", wfscript, m[1], kataVersion)
			}
		}
	}
	// Kernel tarball verification must pin the WKD-fetched keys by
	// fingerprint, not trust the email->key mapping WKD publishes:
	// gpgv against an email-fetched key authenticates nothing if the
	// directory (or its MITM) serves a different key for the address.
	for _, fpr := range []string{
		"B8868C80BA62A1FFFAF5FDA9632D3A06589DA6B1", // autosigner@kernel.org
		"ABAF11C65A2970B130ABE3C479BE3E4300411886", // torvalds@kernel.org
		"647F28654894E3BD457199BE38DBBDC86092693E", // gregkh@kernel.org
	} {
		if !strings.Contains(mods, fpr) {
			t.Errorf("scripts/build-minikube-modules.sh: kernel signing key fingerprint %s must be pinned (WKD is transport, not trust anchor)", fpr)
		}
	}
	for _, wfscript := range []string{"scripts/e2e.sh", "scripts/minikube-test.sh"} {
		if !seen[wfscript] {
			t.Errorf("no pinned Kata chart version in %s", wfscript)
		}
	}
}

// TestAnalyzerPostureIsBlocking pins the static-analysis floor.
func TestAnalyzerPostureIsBlocking(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	for _, want := range []string{
		"go vet -composites.whitelist=false -stdversion=true ./...",
		"shellcheck -x -S style --enable=",
		"add-default-case",
		"biome lint --error-on-warnings",
		"biome format",
		"yamllint -c .yamllint --strict",
	} {
		if !strings.Contains(makefile, want) {
			t.Errorf("Makefile gate must contain %q", want)
		}
	}
	for _, rel := range workflowFiles {
		if strings.Contains(readRepoFile(t, rel), "continue-on-error") {
			t.Errorf("%s: continue-on-error must not downgrade a lint failure", rel)
		}
	}
	biomeJSON := readRepoFile(t, "biome.json")
	for _, want := range []string{
		`"noEmptyPattern": "error"`,
		`"noGlobalObjectCalls": "error"`,
		`"noExtraBooleanCast": "error"`,
		`"noImgElement": "error"`,
		`"useAltText": "error"`,
		`"noNonNullAssertion": "error"`,
	} {
		if !strings.Contains(biomeJSON, want) {
			t.Errorf("biome.json must pin %s at error severity", want)
		}
	}
	for _, rule := range []string{"noEmptyPattern", "noUselessCatch", "noImgElement", "useAltText", "noEqualsToNull", "noConstantBinaryExpressions", "useAwait", "noUselessReturn", "noNoninteractiveElementInteractions"} {
		if n := strings.Count(biomeJSON, `"`+rule+`": "error"`); n < 2 {
			t.Errorf("biome.json: %s must be error in base and index.html override, found %d", rule, n)
		}
	}
	yamllint := readRepoFile(t, ".yamllint")
	for _, want := range []string{"comments-indentation: {}", "require-starting-space: true", "indent-sequences: whatever"} {
		if !strings.Contains(yamllint, want) {
			t.Errorf(".yamllint must keep %q enabled", want)
		}
	}
	if strings.Contains(yamllint, "indentation: disable") || strings.Contains(yamllint, "comments: disable") {
		t.Errorf(".yamllint must not disable indentation/comments rules the tree passes")
	}
	lintJS := readRepoFile(t, ".github/actions/lint-js/action.yml")
	for _, want := range []string{"lint --error-on-warnings", "format internal/dashboard/index.test.cjs"} {
		if !strings.Contains(lintJS, want) {
			t.Errorf(".github/actions/lint-js/action.yml must mirror Makefile lint-js (%q missing); CI and local gates must run the same biome set", want)
		}
	}
	smoke := readRepoFile(t, "scripts/test.sh")
	if !strings.Contains(smoke, "vet -composites.whitelist=false -stdversion=true") {
		t.Errorf("scripts/test.sh: smoke vet must mirror Makefile -composites.whitelist=false -stdversion=true")
	}
	// A skipped smoke check must appear in the summary count, or a green
	// run certifies work that never ran.
	if !strings.Contains(smoke, "${SKIP} skipped") {
		t.Errorf("scripts/test.sh: summary must print the skipped-check count")
	}
}

var fuzzEntryRe = regexp.MustCompile(`(?m)^func Fuzz\w+\(f \*testing\.F\)`)

// fuzzTargetNames walks the tree for Fuzz entry points.
func fuzzTargetNames(t *testing.T) []string {
	t.Helper()
	root := testutil.RepoRoot(t)
	var names []string
	fuzzRe := regexp.MustCompile(`(?m)^func (Fuzz\w+)\(f \*testing\.F\)`)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "assets", "vendor", "bin":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range fuzzRe.FindAllSubmatch(raw, -1) {
			names = append(names, string(m[1]))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk fuzz targets: %v", err)
	}
	return names
}

// TestFuzzLongRunsOnSchedule pins the nightly fuzz-long job.
func TestFuzzLongRunsOnSchedule(t *testing.T) {
	ci := readRepoFile(t, ".github/workflows/ci.yml")
	if !strings.Contains(ci, "schedule:") || !strings.Contains(ci, "cron:") {
		t.Errorf("ci.yml: fuzz-long must run on a schedule")
	}
	job := jobBlocks(ci)["fuzz-long"]
	if job == "" {
		t.Fatal("ci.yml: no fuzz-long job")
	}
	if !strings.Contains(job, "github.event_name == 'schedule'") {
		t.Errorf("ci.yml fuzz-long job: must be schedule-gated")
	}
	if !strings.Contains(job, "make -j4 fuzz-long") {
		t.Errorf("ci.yml fuzz-long job: must run make -j4 fuzz-long")
	}
	// A crasher saved to testdata/fuzz/ dies with the ephemeral runner
	// unless the job uploads it: the upload step must run on every
	// outcome (if: always), or a failing run — the only run that has a
	// crasher to save — skips it.
	if !strings.Contains(job, "actions/upload-artifact@") || !strings.Contains(job, "if: always()") || !strings.Contains(job, "testdata/fuzz/**/crash-*") {
		t.Errorf("ci.yml fuzz-long job: must upload fuzz crashers with if: always() (testdata/fuzz/**/crash-*)")
	}
	docker := jobBlocks(ci)["docker"]
	if idx := strings.Index(docker, "needs:"); idx >= 0 && strings.Contains(docker[idx:], "fuzz-long") {
		t.Errorf("ci.yml docker job: fuzz-long must not be in needs")
	}
	// A crasher is the only saved reproducer; a short retention can expire
	// it before a dormant nightly failure is triaged. Require 90d.
	if !strings.Contains(job, "retention-days: 90") {
		t.Errorf("ci.yml fuzz-long job: crasher artifact must retain 90 days (retention-days: 90), not expire before triage")
	}
	// Every package holding a Fuzz entry point must have a crash-*
	// upload path: a crasher saved under a package the upload step
	// does not list dies with the runner, and the nightly job reports
	// only that it failed. Derive the package from each Fuzz target's
	// file (fuzzTargetNames carries only names), so adding a target in
	// a new package fails here until its path is listed.
	fuzzPkgs := map[string]bool{}
	walkErr := filepath.WalkDir(testutil.RepoRoot(t), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "assets", "vendor", "bin":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if fuzzEntryRe.Match(raw) {
			rel, rerr := filepath.Rel(testutil.RepoRoot(t), filepath.Dir(path))
			if rerr != nil {
				return rerr
			}
			fuzzPkgs[filepath.ToSlash(rel)] = true
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk fuzz packages: %v", walkErr)
	}
	for pkg := range fuzzPkgs {
		if want := pkg + "/testdata/fuzz/**/crash-*"; !strings.Contains(job, want) {
			t.Errorf("ci.yml fuzz-long job: crasher upload missing %q (package %s holds Fuzz targets whose crashers would die with the runner)", want, pkg)
		}
	}
	makefile := readRepoFile(t, "Makefile")
	if !strings.Contains(makefile, "fuzz-long: $(FUZZ_LONG_TARGETS)") {
		t.Errorf("Makefile: fuzz-long must depend on FUZZ_LONG_TARGETS")
	}
	declared := strings.Count(makefile, "-fuzztime=30s")
	if declared == 0 {
		t.Error("Makefile: no fuzz-long targets wired")
	}
	names := fuzzTargetNames(t)
	// The count is derived, not hard-coded: a literal here has drifted
	// twice (29, then 31) while targets were added, leaving this gate
	// red at HEAD each time. The walk-vs-wired comparison below is the
	// real pin.
	if declared != len(names) {
		t.Errorf("Makefile: %d fuzz-long targets wired but %d Fuzz entry points in tree", declared, len(names))
	}
	for _, name := range names {
		if !strings.Contains(makefile, "-fuzz="+name+" -fuzztime=30s") {
			t.Errorf("Makefile fuzz-long: missing -fuzz=%s", name)
		}
	}
}

// TestGateSkipsAndCachesSaySo pins the no-silent-skip lines: a cache
// hit must print its verdict (a never-hitting key must show as a miss,
// not as a fast install), the fuzz-crasher upload must warn rather
// than ignore when a failing run saved nothing, and the Makefile gate
// must print its skipped-test total and its fuzz-seed count so a skip
// or a zero-match corpus cannot pass green under the per-test lines.
func TestGateSkipsAndCachesSaySo(t *testing.T) {
	for _, rel := range workflowFiles {
		body := readRepoFile(t, rel)
		for _, want := range []string{"cache-hit", "cache: hit", "cache: miss"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: cache verdict must print %q (no silent cache skip)", rel, want)
			}
		}
	}
	ci := readRepoFile(t, ".github/workflows/ci.yml")
	if strings.Contains(ci, "if-no-files-found: ignore") {
		t.Error("ci.yml: fuzz-crasher upload must warn, not ignore, when no crashers were saved")
	}
	if !strings.Contains(ci, "if-no-files-found: warn") {
		t.Error("ci.yml: fuzz-crasher upload must set if-no-files-found: warn")
	}
	makefile := readRepoFile(t, "Makefile")
	for _, want := range []string{"test: %s skipped", "test-pkg: %s skipped", "--- SKIP", "fuzz seed cases passed", "--- PASS: Fuzz", "FAILED after", "rebuilding bin/katamaran after smoke failed"} {
		if !strings.Contains(makefile, want) {
			t.Errorf("Makefile gate must print %q (skip counts and per-step times must not be silent)", want)
		}
	}
	if strings.Contains(makefile, "build-katamaran >/dev/null 2>&1 || true") {
		t.Error("Makefile smoke: post-smoke rebuild must not swallow its failure silently (|| true + dropped output)")
	}
	// The fuzz-long job's timing line must derive its target count, not a
	// literal: the hard-coded 37 drifted from the 40 wired targets while
	// the gate stayed green, misreporting the nightly wall budget.
	if strings.Contains(ci, "37 targets") {
		t.Error("ci.yml: fuzz-long timing line must derive the target count (a hard-coded count drifts)")
	}
	if !strings.Contains(ci, "grep -c -- '-fuzztime=30s' Makefile") {
		t.Error("ci.yml fuzz-long job: timing line must count -fuzztime=30s targets from the Makefile")
	}
	lintJS := jobBlocks(ci)["lint-js"]
	if strings.Contains(lintJS, "uses: ./.github/actions/setup-node") {
		t.Error("ci.yml lint-js job: setup-node must not be duplicated; lint-js composite installs Node itself")
	}
	// Every setup-go cache must print its verdict: setup-go restores the
	// Go module cache silently, so a key that never hits (go.mod hash
	// churning, wrong arch) looks like a fast setup step forever. Count
	// verdict steps against setup-go steps per workflow, so a new job
	// copying setup-go without the verdict fails here.
	for _, rel := range workflowFiles {
		body := readRepoFile(t, rel)
		steps := strings.Count(body, "actions/setup-go@")
		verdicts := strings.Count(body, "Report Go module cache verdict")
		ids := strings.Count(body, "id: setup-go")
		if verdicts != steps || ids != steps {
			t.Errorf("%s: %d setup-go steps but %d cache-verdict steps and %d id: setup-go (every setup-go cache must say whether it hit)", rel, steps, verdicts, ids)
		}
		for _, want := range []string{"go module cache: hit", "go module cache: miss", "steps.setup-go.outputs.cache-hit"} {
			if n := strings.Count(body, want); n < steps {
				t.Errorf("%s: %q prints %d times for %d setup-go steps (verdict must cover every job)", rel, want, n, steps)
			}
		}
	}
	// The fuzz-long timing line must survive a failure: a bare
	// `make -j4 fuzz-long` under the runner's default exiting on the
	// failing command drops the elapsed line precisely on the runs
	// worth timing, the same defect `make check` fixed with FAILED
	// lines. Require the failure branch to print and re-exit.
	fuzzJob := jobBlocks(ci)["fuzz-long"]
	for _, want := range []string{"FAILED after", "exit $rc"} {
		if !strings.Contains(fuzzJob, want) {
			t.Errorf("ci.yml fuzz-long job: failure path must print %q (elapsed time must not vanish on the failing run)", want)
		}
	}
}

// TestReproCheckRunsPerPush pins the reproducibility gate to CI's
// per-push build job: release.yml already ran `make repro-check` at tag
// time, but a host-state leak merged from a PR stayed green until the
// next release. The build-and-smoke job must run it (its two builds
// subsume the old single `make -j4 all` there), and the Makefile's
// hostile second pass must stay hostile (locale/timezone/GOARM64/GOWORK
// all differing from the pinned first pass), or the diff compares two
// identical environments and proves nothing.
func TestReproCheckRunsPerPush(t *testing.T) {
	ci := readRepoFile(t, ".github/workflows/ci.yml")
	job := jobBlocks(ci)["build-and-smoke"]
	if job == "" {
		t.Fatal("ci.yml: no build-and-smoke job")
	}
	if !strings.Contains(job, "make repro-check") {
		t.Error("ci.yml build-and-smoke job: must run make repro-check per-push")
	}
	makefile := readRepoFile(t, "Makefile")
	for _, want := range []string{
		"LC_ALL=en_US.UTF-8 TZ=Pacific/Kiritimati",
		"GOOS=darwin GOAMD64=v3 GOARM64=v9.0",
		"GOWORK=$(CURDIR)/.repro-goenv",
		"GOARM64=v8.0",
		"GOWORK=off",
	} {
		if !strings.Contains(makefile, want) {
			t.Errorf("Makefile repro-check/build-%% must contain %q (hostile second pass + arm64/workspace pins)", want)
		}
	}
}

// TestReleaseProvenanceAttestationPermissions pins the release images
// job's SLSA provenance path: build-push-action's provenance: mode=max
// stores the provenance as a GitHub attestation, which needs
// attestations: write and id-token: write on the job. Without them the
// provenance step fails after the image is built (or the push ships
// unattested), so a dropped permission must fail here, not at release.
func TestReleaseProvenanceAttestationPermissions(t *testing.T) {
	rel := readRepoFile(t, ".github/workflows/release.yml")
	images := jobBlocks(rel)["images"]
	if images == "" {
		t.Fatal("release.yml: no images job")
	}
	if !strings.Contains(images, "provenance: mode=max") {
		t.Error("release.yml images job: must build with provenance: mode=max")
	}
	if !strings.Contains(images, "sbom: true") {
		t.Error("release.yml images job: must build with sbom: true (per-release SBOM attestation for consumers/scanners)")
	}
	for _, want := range []string{"attestations: write", "id-token: write", "packages: write"} {
		if !strings.Contains(images, want) {
			t.Errorf("release.yml images job: missing %q (provenance attestation needs it)", want)
		}
	}
}

// TestDockerCacheScopesAreIsolated pins the GHA layer-cache scopes: CI
// and release builds of the same image must not share a scope, or a PR
// build (ci.yml's unscoped scope) can poison the cache a release push
// (release.yml's release- scope) restores from, and vice versa. Each
// workflow's scopes must carry its own prefix, and every cache-to
// scope must have a matching cache-from scope in the same job.
func TestDockerCacheScopesAreIsolated(t *testing.T) {
	ci := readRepoFile(t, ".github/workflows/ci.yml")
	docker := jobBlocks(ci)["docker"]
	if docker == "" {
		t.Fatal("ci.yml: no docker job")
	}
	for _, want := range []string{"scope=${{ matrix.name }}"} {
		if !strings.Contains(docker, want) {
			t.Errorf("ci.yml docker job: cache scope must be %q", want)
		}
	}
	if strings.Contains(docker, "release-") {
		t.Error("ci.yml docker job: must not use the release- cache scope (release cache is isolated)")
	}
	rel := readRepoFile(t, ".github/workflows/release.yml")
	images := jobBlocks(rel)["images"]
	if images == "" {
		t.Fatal("release.yml: no images job")
	}
	if !strings.Contains(images, "scope=release-${{ matrix.name }}") {
		t.Error("release.yml images job: cache scopes must be release-${{ matrix.name }} (isolated from CI/PR cache)")
	}
	for _, want := range []string{"cache-from: type=gha,scope=release-${{ matrix.name }}", "cache-to: type=gha,mode=max,scope=release-${{ matrix.name }}"} {
		if !strings.Contains(images, want) {
			t.Errorf("release.yml images job: missing %q", want)
		}
	}
}

// TestImageBuildsPullPinnedBases pins --pull/pull:true on every image
// build (Makefile image targets + build-push steps): the bases are
// digest-pinned, but without a forced pull a stale local copy of the
// same tag is reused silently, the exact hazard
// build-minikube-modules.sh already guards with --pull. It also pins
// SOURCE_DATE_EPOCH on the local Go builds (build-% and cross-check),
// which previously inherited the host clock while the Dockerfiles and
// image targets pinned it. The smoke rebuild must fail the target,
// not swallow it.
func TestImageBuildsPullPinnedBases(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	for _, want := range []string{
		"$(CE) build --pull --platform=$(IMAGE_PLATFORM)",
		"SOURCE_DATE_EPOCH=$(SOURCE_DATE_EPOCH)",
		"go build -trimpath -buildvcs=false -mod=readonly ./cmd/... ./internal/...",
	} {
		if !strings.Contains(makefile, want) {
			t.Errorf("Makefile: must contain %q (pulled bases + pinned SOURCE_DATE_EPOCH)", want)
		}
	}
	if strings.Contains(makefile, "build-katamaran >/dev/null 2>&1 || true") {
		t.Error("Makefile smoke: rebuild must fail loud, not swallow")
	}
	ci := readRepoFile(t, ".github/workflows/ci.yml")
	if n := strings.Count(jobBlocks(ci)["docker"], "pull: true"); n != 2 {
		t.Errorf("ci.yml docker job: must pull on both build-push steps, got %d pull:true", n)
	}
	rel := readRepoFile(t, ".github/workflows/release.yml")
	if n := strings.Count(jobBlocks(rel)["images"], "pull: true"); n != 2 {
		t.Errorf("release.yml images job: must pull on both build-push steps, got %d pull:true", n)
	}
	for _, want := range []string{"GOAMD64=v1", "GOARM64=v8.0", "LC_ALL=C"} {
		if !strings.Contains(jobBlocks(ci)["cross-build"], want) {
			t.Errorf("ci.yml cross-build job: must pin %q (mirrors build-%%)", want)
		}
	}
}

// TestDependabotDockerEntriesNameRealDockerfiles pins that every
// docker-ecosystem entry in dependabot.yml names a directory holding a
// real Dockerfile* file. Dependabot's docker ecosystem only scans
// Dockerfile* files, so an entry for a directory without one (the old
// /scripts entry for the heredoc-generated builder in
// build-minikube-modules.sh) silently never proposes the digest bump
// it claims to own.
func TestDependabotDockerEntriesNameRealDockerfiles(t *testing.T) {
	body := readRepoFile(t, ".github/dependabot.yml")
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if !strings.Contains(line, "package-ecosystem: docker") {
			continue
		}
		dir := "."
		for j := i + 1; j < len(lines) && j <= i+4; j++ {
			if m := regexp.MustCompile(`directory:\s*/?(.+)$`).FindStringSubmatch(strings.TrimSpace(lines[j])); m != nil {
				dir = m[1]
				break
			}
		}
		matches, _ := filepath.Glob(filepath.Join(testutil.RepoRoot(t), dir, "Dockerfile*"))
		if len(matches) == 0 {
			t.Errorf(".github/dependabot.yml: docker entry for %q names no Dockerfile* file; Dependabot would never scan it", dir)
		}
	}
}

// TestGatedJobsSaySo pins the no-silent-skip lines for event-gated
// jobs and the docker chain (prerequisite-note prints the skips,
// docker needs cross-build but not PR-only/schedule-only jobs, and
// the Makefile node harness fails loud on an empty glob).
func TestGatedJobsSaySo(t *testing.T) {
	ci := readRepoFile(t, ".github/workflows/ci.yml")
	note := jobBlocks(ci)["prerequisite-note"]
	if note == "" {
		t.Fatal("ci.yml: no prerequisite-note job")
	}
	if !strings.Contains(note, "if: always()") {
		t.Error("ci.yml prerequisite-note job: must run with if: always()")
	}
	for _, want := range []string{"skipped: dependency-review", "skipped: fuzz-long"} {
		if !strings.Contains(ci, want) {
			t.Errorf("ci.yml: prerequisite-note must print %q (no silent skipped job)", want)
		}
	}
	if !strings.Contains(jobBlocks(ci)["dependency-review"], "github.event_name == 'pull_request'") {
		t.Error("ci.yml dependency-review job: must stay pull_request-gated")
	}
	if !strings.Contains(jobBlocks(ci)["fuzz-long"], "github.event_name == 'schedule'") {
		t.Error("ci.yml fuzz-long job: must stay schedule-gated")
	}
	docker := jobBlocks(ci)["docker"]
	idx := strings.Index(docker, "needs:")
	if idx < 0 || !strings.Contains(docker[idx:], "cross-build") {
		t.Error("ci.yml docker job: needs must include cross-build (dev-host break must not pass the chain)")
	}
	if idx >= 0 && (strings.Contains(docker[idx:], "dependency-review") || strings.Contains(docker[idx:], "fuzz-long")) {
		t.Error("ci.yml docker job: needs must not include dependency-review/fuzz-long (skipped need skips docker on push/schedule)")
	}
	makefile := readRepoFile(t, "Makefile")
	if !strings.Contains(makefile, "no dashboard node tests matched") {
		t.Error("Makefile test: node harness glob match of zero files must fail loud, not exit 0 with no tests")
	}
}

// TestWorkflowShellUsesDoubleBrackets pins require-double-brackets
// posture (enabled for tracked .sh files by make lint-shell) on the
// shell inside workflow and composite run blocks, which git ls-files
// '*.sh' cannot reach. Every run block here executes under bash
// (explicit shell: bash in composites, the ubuntu runner default in
// workflows), so [[ ]] is safe at every site.
func TestWorkflowShellUsesDoubleBrackets(t *testing.T) {
	single := regexp.MustCompile(`if \[ [^]]* \]; then`)
	for _, rel := range append(append([]string{}, workflowFiles...), compositeActionFiles...) {
		for n, line := range strings.Split(readRepoFile(t, rel), "\n") {
			if single.MatchString(line) {
				t.Errorf("%s:%d: workflow shell must use [[ ]] (lint-shell require-double-brackets posture): %s", rel, n+1, strings.TrimSpace(line))
			}
		}
	}
}

// TestCrossCheckMirrorsCI pins the local cross-build/vet loop to CI's
// cross-build job: README and TESTING.md claim darwin/windows dev-host
// cross-builds, but only CI exercised that claim, so a unix syscall
// leaking into shared code broke the darwin dev loop in silence until
// push. make cross-check must run the identical target list CI runs,
// with no bin/ output (go build ./cmd/... ./internal/... writes only to
// the build cache), or the local loop and the after-push gate diverge.
func TestCrossCheckMirrorsCI(t *testing.T) {
	targets := "darwin/amd64 darwin/arm64 windows/amd64 windows/arm64"
	ci := readRepoFile(t, ".github/workflows/ci.yml")
	job := jobBlocks(ci)["cross-build"]
	if job == "" {
		t.Fatal("ci.yml: no cross-build job")
	}
	// One matrix job per target: four cold cross-builds in one job never fit its 5-minute timeout.
	if !strings.Contains(job, "target: ["+strings.ReplaceAll(targets, " ", ", ")+"]") {
		t.Errorf("ci.yml cross-build job: matrix must list %q", targets)
	}
	makefile := readRepoFile(t, "Makefile")
	for _, want := range []string{
		"for target in " + targets,
		"CGO_ENABLED=0",
		"go build -trimpath -buildvcs=false -mod=readonly ./cmd/... ./internal/...",
		"GOPROXY=off GOSUMDB=off GOPRIVATE=off GOTOOLCHAIN=local GOROOT= GO111MODULE= GOFIPS140=",
		"go vet -composites.whitelist=false -stdversion=true ./...",
		"GOROOT= GO111MODULE= GOFIPS140=",
		"gofmt -s -w",
		"module cache populated",
	} {
		if !strings.Contains(makefile, want) {
			t.Errorf("Makefile local loop must contain %q (cross-check/fmt/doctor must mirror CI)", want)
		}
	}
}

// TestContributorLoopPinsCompiler pins the fresh-clone loop: every
// Go-running local target must depend on check-go, or `make test-pkg`
// passes green on go.mod's floor while `make check` and CI require
// GO_PIN exactly. `make setup` must warm the cache with the pinned
// fetch env (bare `go mod download` inherits ambient GOPROXY) and must
// not be folded into `make check`. Smoke's rebuild must not swallow
// failure (`|| true` left a missing bin/katamaran silent).
func TestContributorLoopPinsCompiler(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	for _, want := range []string{
		"vet: check-go",
		"fmt: check-go",
		"test: check-go check-node check-race",
		"test-pkg: check-go check-race",
		"smoke: check-go",
		"fuzz: check-go",
		"setup: check-go",
		"GOPROXY=https://proxy.golang.org,direct GOSUMDB=sum.golang.org GOPRIVATE=off GOTOOLCHAIN=local go mod download",
		"make setup",
	} {
		if !strings.Contains(makefile, want) {
			t.Errorf("Makefile contributor loop must contain %q", want)
		}
	}
	if strings.Contains(makefile, "build-katamaran >/dev/null 2>&1 || true") {
		t.Error("Makefile smoke: post-test rebuild failure must fail loud, not silent")
	}
	for _, rel := range []string{"README.md", "CONTRIBUTING.md", "docs/TESTING.md"} {
		body := readRepoFile(t, rel)
		if !strings.Contains(body, "make setup") {
			t.Errorf("%s: fresh-clone docs must name `make setup`", rel)
		}
	}
}
