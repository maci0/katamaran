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
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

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
			t.Fatalf("go.mod not found above %s", dir)
		}
		dir = parent
	}
}

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), rel))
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

// TestExternalActionsAreSHAPinned pins every non-local uses: reference
// to a full 40-hex commit SHA.
func TestExternalActionsAreSHAPinned(t *testing.T) {
	for _, rel := range workflowFiles {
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
}
