package dashboard

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// namespaceScope is the dashboard's authorization chokepoint over
// namespace-scoped objects. The dashboard's ServiceAccount can read every
// pod in the cluster and creates hostPID migration Jobs in kube-system, so
// without this scope any caller reaching /api/migrate or /api/pods reaches
// objects in every namespace, not just their own. The Migration CRD path
// pins pod references to the CR's namespace for the same reason (see
// controller.specToRequest); this is the dashboard-side equivalent.
//
// An unset variable means unrestricted: the dashboard ships as a
// cluster-admin tool reached over `kubectl port-forward`, so cluster-wide
// access is the default posture. Setting KATAMARAN_ALLOWED_NAMESPACES
// narrows both the read surface and the migration surface to the listed
// namespaces. A variable that is set but names no namespace (" , , ") is a
// misconfiguration, not an opt-out: it fails at startup instead of silently
// widening back to every namespace.
type namespaceScope struct {
	allowed map[string]struct{}
}

// newNamespaceScope parses a comma-separated namespace allowlist. Entries
// are validated as DNS-1123 labels so a typo fails at startup instead of
// silently authorizing nothing (or, worse, everything). set reports
// whether the variable was present at all (os.LookupEnv): unset is the
// documented cluster-wide default, while set-but-blank (including "") is
// a startup error, so callers must not collapse the two via Getenv.
//
// Entries are canonicalized at ingestion — one leading BOM stripped
// (an env value saved from an editor with a UTF-8 BOM, like the
// dashboard form values), surrounding whitespace trimmed, then NFC —
// and stored in that canonical form. allows applies the same
// canonicalization to the candidate, mirroring orchestrator.SameNode /
// samePod: an NFD spelling (macOS client) of the same namespace must
// match, not silently authorize nothing. DNS-1123 labels are ASCII, so
// the normalizer is a no-op on the common path; the BOM/trim steps are
// what an operator-pasted allowlist actually trips on.
func newNamespaceScope(csv string, set bool) (namespaceScope, error) {
	scope := namespaceScope{allowed: map[string]struct{}{}}
	for _, ns := range strings.Split(csv, ",") {
		ns = canonicalNamespace(ns)
		if ns == "" {
			continue
		}
		if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
			return namespaceScope{}, fmt.Errorf("invalid namespace %q in KATAMARAN_ALLOWED_NAMESPACES: %s", ns, strings.Join(errs, "; "))
		}
		scope.allowed[ns] = struct{}{}
	}
	// Distinguish "not set" from "set to empty": the former is the
	// documented cluster-wide default, the latter means the operator tried
	// to scope the dashboard and named no namespace, so leaving it
	// unrestricted would invert their intent.
	if set && len(scope.allowed) == 0 {
		return namespaceScope{}, fmt.Errorf("KATAMARAN_ALLOWED_NAMESPACES is set but names no namespace; set it to a comma-separated namespace list or unset it to allow every namespace")
	}
	return scope, nil
}

// canonicalNamespace is the one canonical form for an allowlist entry
// or a candidate namespace: leading BOMs stripped, surrounding
// whitespace trimmed, NFC-normalized. Stored entries and lookups must
// both pass through it or byte equality splits NFC/NFD twins. The
// strip/trim/strip/trim order mirrors cleanFormValues for identity form
// fields: a BOM hiding behind whitespace (or sheltering a second BOM,
// as in BOM+tab+BOM+value) survives a single strip, so one pass would
// store a BOM-headed entry that a clean candidate never matches.
func canonicalNamespace(ns string) string {
	return norm.NFC.String(strings.TrimSpace(stripBOM(strings.TrimSpace(stripBOM(ns)))))
}

// allows reports whether the dashboard may act on an object in ns. The
// zero namespaceScope (no allowlist configured) allows everything. The
// candidate is canonicalized like the stored entries, so an NFD or
// BOM/space-padded spelling of an allowed namespace matches.
func (s namespaceScope) allows(ns string) bool {
	if len(s.allowed) == 0 {
		return true
	}
	_, ok := s.allowed[canonicalNamespace(ns)]
	return ok
}

// names returns the allowlist, for the startup log line.
func (s namespaceScope) names() []string {
	return slices.Sorted(maps.Keys(s.allowed))
}

// filterPods drops pods outside the allowlist so /api/pods never discloses
// a namespace the caller could not migrate. The result is never nil, so the
// endpoint answers [] rather than a JSON null on an empty match.
func (s namespaceScope) filterPods(pods []orchestrator.PodInfo) []orchestrator.PodInfo {
	if len(s.allowed) == 0 {
		if pods == nil {
			return []orchestrator.PodInfo{}
		}
		return pods
	}
	kept := make([]orchestrator.PodInfo, 0, len(pods))
	for _, p := range pods {
		if s.allows(p.Namespace) {
			kept = append(kept, p)
		}
	}
	return kept
}
