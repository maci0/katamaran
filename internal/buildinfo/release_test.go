package buildinfo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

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
			t.Fatal("could not find go.mod above the working directory")
		}
		dir = parent
	}
}

// sectionAfter returns the text between a markdown heading and the next
// heading of the same level.
func sectionAfter(text, heading string) string {
	start := strings.Index(text, heading)
	if start < 0 {
		return ""
	}
	rest := text[start+len(heading):]
	if end := strings.Index(rest, "\n## "); end >= 0 {
		return rest[:end]
	}
	return rest
}

// TestSupportedVersionMatchesRelease pins the security-support statement to
// the released version. SECURITY.md promises fixes on the current line only,
// and the table is the statement consumers read to learn whether their
// version still gets them. It was last hand-edited at 0.6.x and stayed there
// through three later releases, so a reader of 0.8.1 was told the version
// they ran was unsupported.
func TestSupportedVersionMatchesRelease(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	changelog, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatalf("read CHANGELOG.md: %v", err)
	}
	security, err := os.ReadFile(filepath.Join(root, "SECURITY.md"))
	if err != nil {
		t.Fatalf("read SECURITY.md: %v", err)
	}

	released := regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.\d+)\]`).FindStringSubmatch(string(changelog))
	if released == nil {
		t.Fatal("CHANGELOG.md has no released version section")
	}
	current := released[1][:strings.LastIndex(released[1], ".")]

	table := sectionAfter(string(security), "## Supported versions")
	if table == "" {
		t.Fatal("SECURITY.md has no Supported versions section")
	}
	row := regexp.MustCompile(`(?m)^\| (` + regexp.QuoteMeta(current) + `\.x) \(current\) \| yes \|`).FindStringSubmatch(table)
	if row == nil {
		t.Errorf("SECURITY.md support table does not name %s.x as the current supported line; the latest release is %s", current, released[1])
	}

	if !strings.Contains(string(changelog), "## ["+released[1]+"]") {
		t.Errorf("CHANGELOG.md has no section for %s", released[1])
	}
	if !strings.Contains(Version, released[1]) {
		t.Errorf("buildinfo.Version %q does not carry the latest released version %s", Version, released[1])
	}

	// CommonMark resolves the first definition of a reference link and
	// ignores the rest. The compare links have to live in one block after
	// the last section: a definition left between sections wins, and the
	// footer copy that a release updates never takes effect.
	body, footer, ok := strings.Cut(string(changelog), "\n[Unreleased]:")
	if !ok {
		t.Fatal("CHANGELOG.md has no [Unreleased] link definition")
	}
	if strings.Contains(body, "\n[0.") {
		t.Errorf("CHANGELOG.md defines a version link before the footer block, which shadows the footer definition")
	}
	defined := map[string]bool{}
	for _, line := range strings.Split(footer, "\n") {
		if m := regexp.MustCompile(`^\[(\d+\.\d+\.\d+)\]:`).FindStringSubmatch(line); m != nil {
			defined[m[1]] = true
		}
	}
	for _, heading := range regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.\d+)\]`).FindAllStringSubmatch(string(changelog), -1) {
		if !defined[heading[1]] {
			t.Errorf("CHANGELOG.md section %s has no footer link definition", heading[1])
		}
	}

	// The Unreleased compare link must start at the latest released
	// version. At release time release.yml moves the heading to that
	// version and the [Unreleased] link is the only thing pointing at
	// HEAD-vs-release, so a stale base silently breaks the next
	// release's diff link. An Unreleased with no entries yet still
	// needs the live base once a release above `released` exists.
	if !strings.Contains(string(changelog), "\n[Unreleased]: https://github.com/maci0/katamaran/compare/v"+released[1]+"...HEAD") {
		t.Errorf("CHANGELOG.md [Unreleased] link does not compare v%s...HEAD", released[1])
	}
}

// TestUnreleasedBreakingChangesPresent pins the pre-1.0 contract stated at
// the top of CHANGELOG.md ("every such change is listed under Breaking
// changes or Removed") to the shipped behavior: the multifd default of 4
// is the one default change every entry point shares, and it must stay
// discoverable in Unreleased until it is released under a version heading.
// Without the pin, the entry can be dropped in an edit and the next minor
// ships a behavior change no consumer was told about, which is exactly
// how the 0.9.0 entry went missing until audited against the diff.
func TestUnreleasedBreakingChangesPresent(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	changelog, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatalf("read CHANGELOG.md: %v", err)
	}
	unreleased := sectionAfter(string(changelog), "## [Unreleased]")
	if unreleased == "" {
		t.Fatal("CHANGELOG.md has no [Unreleased] section")
	}
	// Once the multifd default is released under a numbered heading, the
	// Unreleased pin no longer applies; the released section carries it.
	released := regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.\d+)\]`).FindStringSubmatch(string(changelog))
	if released != nil && strings.Contains(sectionAfter(string(changelog), "## ["+released[1]+"]"), "multifd") {
		return
	}
	breaking := sectionAfter(unreleased, "### Breaking changes")
	if breaking == "" {
		t.Fatal("CHANGELOG.md [Unreleased] has no Breaking changes subsection; pre-1.0 contract requires listing breaking changes there")
	}
	for _, want := range []string{"multifd", "KATAMARAN_ALLOWED_NAMESPACES", "DefaultDowntimeMS"} {
		if !strings.Contains(breaking, want) {
			t.Errorf("[Unreleased] Breaking changes does not mention %q; see migcontract.DefaultMultifdChannels, newNamespaceScope, and migcontract.DefaultDowntimeMS", want)
		}
	}
}

// TestUnreleasedLogKeysMatchSetupLogger pins the log-key rename claim to
// the code: canonicalAttrs is installed as ReplaceAttr for both handlers in
// SetupLogger, so text mode renames time=/level=/msg= too. Once the rename
// is released under a numbered heading the pin is moot.
func TestUnreleasedLogKeysMatchSetupLogger(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	changelog, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatalf("read CHANGELOG.md: %v", err)
	}
	released := regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.\d+)\]`).FindStringSubmatch(string(changelog))
	if released != nil && strings.Contains(sectionAfter(string(changelog), "## ["+released[1]+"]"), "@timestamp") {
		return
	}
	unreleased := sectionAfter(string(changelog), "## [Unreleased]")
	if !strings.Contains(unreleased, "@timestamp") || !strings.Contains(unreleased, "log.level") {
		t.Fatal("CHANGELOG.md [Unreleased] does not document the @timestamp/log.level log-key rename")
	}
	if strings.Contains(unreleased, "text mode keeps") {
		t.Error("CHANGELOG.md claims text mode keeps old keys; SetupLogger canonicalAttrs renames both handlers")
	}
}

// TestUnreleasedDocumentsStagedValidations pins the remaining staged
// fail-fast validations to their changelog entries: zoned migration IPs
// (validateTunnelAddrs, orchestrator destIP checks), the same-pod
// rejection (samePod in orchestrator.Validate), padded QMP socket and
// replay-cmdline rejection (validateQMPSocket/validateConfigPath), the
// factory probe absolute-path requirement, and Quit with a dead caller
// context. Each shipped without an entry once; the pin keeps the next
// minor honest until they are released under a numbered heading.
func TestUnreleasedDocumentsStagedValidations(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	changelog, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatalf("read CHANGELOG.md: %v", err)
	}
	released := regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.\d+)\]`).FindStringSubmatch(string(changelog))
	section := sectionAfter(string(changelog), "## [Unreleased]")
	if released != nil && strings.Contains(sectionAfter(string(changelog), "## ["+released[1]+"]"), "zone") {
		return
	}
	breaking := sectionAfter(section, "### Breaking changes")
	for _, want := range []string{"zone", "same pod", "--qmp", "probe", "Quit"} {
		if !strings.Contains(breaking, want) {
			t.Errorf("[Unreleased] Breaking changes does not mention %q; see validateTunnelAddrs, samePod, validateQMPSocket, runProbeCLI, and factory Quit", want)
		}
	}
	for _, want := range []string{"BOM", "NFC", "tap0_kata", "Last-Modified", "0600", "continue token"} {
		if !strings.Contains(section, want) {
			t.Errorf("[Unreleased] does not mention %q; see canonicalNamespace, RunDestination pod mode, serveHome, shim log path, and advanceContinueToken", want)
		}
	}
}

// TestUnreleasedDepVersionsMatchGoMod pins Unreleased dep claims to go.mod.
func TestUnreleasedDepVersionsMatchGoMod(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	changelog, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatalf("read CHANGELOG.md: %v", err)
	}
	gomod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	released := regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.\d+)\]`).FindStringSubmatch(string(changelog))
	section := sectionAfter(string(changelog), "## [Unreleased]")
	if released != nil && strings.Contains(sectionAfter(string(changelog), "## ["+released[1]+"]"), "golang.org/x/net") {
		return
	}
	for _, mod := range []string{"golang.org/x/net", "golang.org/x/term", "golang.org/x/sys", "golang.org/x/text", "k8s.io/api", "k8s.io/client-go"} {
		m := regexp.MustCompile(regexp.QuoteMeta(mod) + `\s+(v[0-9][^\s)]*)`).FindSubmatch(gomod)
		if m == nil {
			continue
		}
		want := string(m[1])
		found := false
		for _, line := range strings.Split(section, "\n") {
			if strings.Contains(line, mod) && strings.Contains(line, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("[Unreleased] does not name %s %s from go.mod on a line with the module", mod, want)
		}
	}
	if breaking := sectionAfter(section, "### Breaking changes"); breaking != "" {
		if strings.Contains(breaking, "apiserver unavailable:") {
			t.Error("Unreleased documents per-cause readyz messages as wire messages; code sends generic not ready")
		}
	}
}

// TestUnreleasedAnnouncesCurrentReleaseSurfaces pins two more entries a
// consumer needs before the next minor: the new status.sourcePodUID field
// the closed status schema now declares, and the PrometheusRule the
// monitoring install gains. The pins keep both discoverable until
// released under a numbered heading.
func TestUnreleasedAnnouncesCurrentReleaseSurfaces(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	changelog, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatalf("read CHANGELOG.md: %v", err)
	}
	released := regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.\d+)\]`).FindStringSubmatch(string(changelog))
	section := sectionAfter(string(changelog), "## [Unreleased]")
	if released != nil {
		if rel := sectionAfter(string(changelog), "## ["+released[1]+"]"); strings.Contains(rel, "sourcePodUID") && strings.Contains(rel, "PrometheusRule") {
			return
		}
	}
	for _, want := range []string{"sourcePodUID", "PrometheusRule"} {
		if !strings.Contains(section, want) {
			t.Errorf("[Unreleased] does not mention %q; see config/crd/migration.yaml status and deploy/monitoring.yaml", want)
		}
	}
}
