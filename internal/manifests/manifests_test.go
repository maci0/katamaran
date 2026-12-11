// Package manifests holds no code. Its test decodes every first-party
// Kubernetes manifest in the tree into typed API objects, which is the
// stand-in for a schema validator (kubeconform) on a machine that has none.
//
// It covers the same ground a standalone validator would, and two things it
// would not: cross-file ServiceAccount references, and single-owner
// declarations for cluster-scoped RBAC that more than one file could emit.
package manifests

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
)

// Types with no schema in the Go clientset: the repo's own CRD, the CRD
// kind itself, a kind owned by an optional operator, and the kind-cluster
// config kind. They are named here so a misspelled apiVersion cannot pass
// as "just another unknown kind".
var crdGroupKinds = map[string]bool{
	"apiextensions.k8s.io":  true, // the CustomResourceDefinition kind itself
	"monitoring.coreos.com": true, // ServiceMonitor, needs a Prometheus Operator
	"katamaran.io":          true, // Migration, defined by config/crd/migration.yaml
	"kind.x-k8s.io":         true, // kind cluster configs under scripts/manifests
}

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

// manifestFiles returns every first-party manifest the applier can be
// pointed at. The orchestrator's Job templates are included: they are
// rendered with ${VAR} placeholders, but the placeholders are string
// substitutions, so the surrounding document still has to be valid.
// scripts/manifests is included so the e2e/sweep test pods get the same
// decode checks as the install manifests; their ${VAR} placeholders
// (see nfs-server.yaml) are string substitutions, so they decode the same
// way. The kind configs under scripts/manifests are not API objects and
// stay out via the kind filter in decodeAll's callers.
func manifestFiles(t *testing.T) []string {
	t.Helper()
	root := repoRoot(t)
	var files []string
	for _, dir := range []string{
		"deploy",
		"config/crd",
		"demo",
		"internal/orchestrator/templates",
		// Per-test scratch manifests applied by scripts/e2e.sh and
		// scripts/sweep.sh. The ${VAR} placeholders are envsubst'd by the
		// scripts before apply, and every substituted field is a string,
		// so the documents still have to decode into typed objects.
		"scripts/manifests",
	} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml") {
				files = append(files, filepath.Join(root, dir, name))
			}
		}
	}
	return files
}

// decodeAll splits a possibly multi-document YAML stream and returns each
// non-empty document as an unstructured object.
func decodeAll(t *testing.T, path string) []*unstructured.Unstructured {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out []*unstructured.Unstructured
	reader := k8syaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("%s: split: %v", path, err)
		}
		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}
		obj := &unstructured.Unstructured{}
		if err := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(doc), 4096).Decode(obj); err != nil {
			t.Fatalf("%s: decode: %v", path, err)
		}
		if obj.GetKind() == "" {
			continue
		}
		out = append(out, obj)
	}
}

// TestManifestsDecodeTyped is the schema-validation pass. A field the typed
// object does not know, or a scalar that retyped on the way in (a bare `1`
// where a string is required, a quoted number where an int is required),
// fails the decode or the conversion.
func TestManifestsDecodeTyped(t *testing.T) {
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(repoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			gvk := obj.GroupVersionKind()
			if crdGroupKinds[gvk.Group] {
				if obj.GetKind() == "" {
					t.Fatalf("%s: document has no kind", rel)
				}
				continue
			}
			typed, err := clientgoscheme.Scheme.New(gvk)
			if err != nil {
				t.Fatalf("%s: %s is not a known API type: %v", rel, gvk, err)
			}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, typed); err != nil {
				t.Errorf("%s: %s does not fit %T: %v", rel, gvk, typed, err)
				continue
			}
			// The conversion is not strict, so a field name the API type
			// does not define is dropped silently and the apply succeeds
			// against a server that validates strictly. Round-tripping and
			// diffing catches it: what the converter could not represent
			// comes back missing.
			round, err := runtime.DefaultUnstructuredConverter.ToUnstructured(typed)
			if err != nil {
				t.Errorf("%s: %s does not round-trip: %v", rel, gvk, err)
				continue
			}
			// Both sides go through JSON so nested objects are plain
			// map[string]any on each: the converter emits a typed
			// map[string]string for label and selector maps, which would
			// otherwise look like a scalar to the diff and stop the walk.
			roundNorm, err := normalize(round)
			if err != nil {
				t.Errorf("%s: %s: %v", rel, gvk, err)
				continue
			}
			srcNorm, err := normalize(obj.Object)
			if err != nil {
				t.Errorf("%s: %s: %v", rel, gvk, err)
				continue
			}
			for _, path := range missingFields(srcNorm, roundNorm, "") {
				t.Errorf("%s: %s: %s is not a field of %T; the apiserver rejects it under strict field validation",
					rel, gvk, path, typed)
			}
		}
	}
}

// normalize re-decodes a value through JSON so every nested object is a
// map[string]any regardless of what concrete map type produced it.
func normalize(v map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	return out, nil
}

// missingFields walks two decoded objects and returns the dotted paths
// present in src but absent from dst. Only presence is compared, not value:
// the converter normalises some values on the way through (a resource
// Quantity is a string in YAML and a struct in Go), and a field the schema
// does not define never survives the trip back at all.
func missingFields(src, dst map[string]any, prefix string) []string {
	var out []string
	for _, key := range sortedKeys(src) {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		sv := src[key]
		dv, ok := dst[key]
		if !ok {
			// An explicitly empty list or map normalises away: the Go
			// fields are omitempty slices, so `args: []` round-trips to
			// no key at all. That is not an unknown field.
			if isEmptyContainer(sv) {
				continue
			}
			out = append(out, path)
			continue
		}
		sm, sok := sv.(map[string]any)
		dm, dok := dv.(map[string]any)
		if sok && dok {
			out = append(out, missingFields(sm, dm, path)...)
			continue
		}
		// Structured lists carry the same risk as maps: a typo in a port,
		// env var or volume mount entry is the most common way an invalid
		// manifest survives review.
		sl, sok := sv.([]any)
		dl, dok := dv.([]any)
		if sok && dok {
			for i := range sl {
				if i >= len(dl) {
					break
				}
				se, eok := sl[i].(map[string]any)
				de, fok := dl[i].(map[string]any)
				if eok && fok {
					out = append(out, missingFields(se, de, fmt.Sprintf("%s[%d]", path, i))...)
				}
			}
		}
	}
	return out
}

// isEmptyContainer reports whether v is an empty list or map.
func isEmptyContainer(v any) bool {
	switch t := v.(type) {
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return false
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestCRDsAreWellFormed covers the CRD manifests, which the typed pass skips
// because apiextensions types are not in the clientset. A CRD the apiserver
// rejects takes the whole install with it, and these are the fields it
// rejects on: a name that disagrees with spec.names.plural, a scope that is
// neither Namespaced nor Cluster, no served version, or no storage version.
func TestCRDsAreWellFormed(t *testing.T) {
	root := repoRoot(t)
	crdDir := filepath.Join(root, "config", "crd")
	entries, err := os.ReadDir(crdDir)
	if err != nil {
		t.Fatalf("read config/crd: %v", err)
	}

	found := 0
	for _, e := range entries {
		path := filepath.Join(crdDir, e.Name())
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() != "CustomResourceDefinition" {
				continue
			}
			found++
			rel, _ := filepath.Rel(root, path)
			group, _, _ := unstructured.NestedString(obj.Object, "spec", "group")
			plural, _, _ := unstructured.NestedString(obj.Object, "spec", "names", "plural")
			kind, _, _ := unstructured.NestedString(obj.Object, "spec", "names", "kind")
			scope, _, _ := unstructured.NestedString(obj.Object, "spec", "scope")

			if want := plural + "." + group; obj.GetName() != want {
				t.Errorf("%s: metadata.name is %q but spec.names.plural + spec.group is %q", rel, obj.GetName(), want)
			}
			if scope != "Namespaced" && scope != "Cluster" {
				t.Errorf("%s: spec.scope is %q, want Namespaced or Cluster", rel, scope)
			}
			if kind == "" {
				t.Errorf("%s: spec.names.kind is empty", rel)
			}

			versions, _, _ := unstructured.NestedSlice(obj.Object, "spec", "versions")
			if len(versions) == 0 {
				t.Errorf("%s: spec.versions is empty, so no API is served", rel)
				continue
			}
			served, storage := 0, 0
			for i, v := range versions {
				m, ok := v.(map[string]any)
				if !ok {
					t.Errorf("%s: spec.versions[%d] is not an object", rel, i)
					continue
				}
				if s, _ := m["served"].(bool); s {
					served++
				}
				if s, _ := m["storage"].(bool); s {
					storage++
				}
				if _, ok := m["schema"]; !ok {
					t.Errorf("%s: version %v has no schema; a structural schema is required to prune unknown fields",
						rel, m["name"])
				}
			}
			if served == 0 {
				t.Errorf("%s: no version has served: true", rel)
			}
			if storage != 1 {
				t.Errorf("%s: %d versions have storage: true, want exactly 1", rel, storage)
			}
			// Status is written only by the controller, so a closed schema
			// there turns a writer typo (a status key the CR never carries)
			// into an apply-time rejection instead of a silently dropped
			// update. Spec stays open: the apiserver prunes an unknown
			// operator key rather than rejecting the apply, and the
			// controller validates the values it reads. Pin the stance so
			// a future edit cannot quietly reopen status.
			for _, v := range versions {
				m, ok := v.(map[string]any)
				if !ok {
					continue
				}
				schemaMap, _, _ := unstructured.NestedMap(m, "schema", "openAPIV3Schema")
				statusSchema, found, _ := unstructured.NestedMap(schemaMap, "properties", "status")
				if !found {
					t.Errorf("%s: version %v has no status schema", rel, m["name"])
					continue
				}
				if ap, ok := statusSchema["additionalProperties"].(bool); !ok || ap {
					t.Errorf("%s: version %v status.additionalProperties = %v, want false (closed: controller-written keys only)",
						rel, m["name"], statusSchema["additionalProperties"])
				}
			}
		}
	}
	if found == 0 {
		t.Fatal("no CustomResourceDefinition found under config/crd")
	}
}

// TestServiceAccountReferencesResolve checks every serviceAccountName a
// workload in the tree names against the ServiceAccounts the install
// manifests declare. A pod whose ServiceAccount does not exist never starts,
// and the failure surfaces at migration time rather than at apply time, so
// nothing else in the tree reports it.
func TestServiceAccountReferencesResolve(t *testing.T) {
	root := repoRoot(t)
	declared := map[string][]string{}
	referenced := map[string][]string{}

	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(root, path)
		for _, obj := range decodeAll(t, path) {
			gvk := obj.GroupVersionKind()
			if crdGroupKinds[gvk.Group] {
				continue
			}
			switch obj.GetKind() {
			case "ServiceAccount":
				// Only install manifests own a ServiceAccount for the
				// applier; scripts/manifests are per-test scratch pods.
				if strings.HasPrefix(rel, "deploy"+string(filepath.Separator)) {
					declared[obj.GetName()] = append(declared[obj.GetName()], rel)
				}
			case "Pod":
				sa, _, _ := unstructured.NestedString(obj.Object, "spec", "serviceAccountName")
				if sa != "" {
					referenced[sa] = append(referenced[sa], rel)
				}
			case "Deployment", "DaemonSet", "StatefulSet", "Job", "CronJob":
				// serviceAccountName lives on the pod spec, not on a
				// container: reading it off containers (the only other
				// plausible place) matches nothing in any manifest and
				// turns this check vacuous for every templated workload.
				// CronJob nests the template one level deeper.
				templateSpec := []string{"spec", "template", "spec"}
				if obj.GetKind() == "CronJob" {
					templateSpec = []string{"spec", "jobTemplate", "spec", "template", "spec"}
				}
				sa, _, _ := unstructured.NestedString(obj.Object, append(templateSpec, "serviceAccountName")...)
				if sa != "" {
					referenced[sa] = append(referenced[sa], rel)
				}
			}
		}
	}

	if len(referenced) == 0 {
		t.Fatal("no serviceAccountName reference found; the resolve check passed vacuously")
	}
	for sa, users := range referenced {
		owners, ok := declared[sa]
		if !ok {
			t.Errorf("serviceAccountName %q (used by %s) is declared by no manifest in deploy/",
				sa, strings.Join(users, ", "))
			continue
		}
		// Two files emitting the same ServiceAccount means the applier's
		// last-wins ordering decides which one's teardown removes it, so
		// the other producer silently loses its Jobs' identity.
		if len(owners) > 1 {
			t.Errorf("serviceAccountName %q is declared by %d files (%s); it needs exactly one owner",
				sa, len(owners), strings.Join(owners, ", "))
		}
	}
}

// TestServiceMonitorsSelectADeclaredService guards the split between
// deploy/metrics-services.yaml (core/v1, applies anywhere) and
// deploy/monitoring.yaml (ServiceMonitor, needs a Prometheus Operator). A
// selector that matches no Service scrapes nothing, and Prometheus reports
// no error, so a rename on one side is invisible until the graph goes flat.
func TestServiceMonitorsSelectADeclaredService(t *testing.T) {
	root := repoRoot(t)
	// A ServiceMonitor selects Services by their metadata.labels, not by
	// spec.selector (the pod selector). Reading spec.selector passes only
	// while the two label sets coincide, so a rename on either side alone
	// is invisible.
	svcLabels := map[string]bool{}
	svcPorts := map[string]map[string]bool{} // "ns/name" -> port names
	for _, path := range manifestFiles(t) {
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() != "Service" {
				continue
			}
			for k, v := range obj.GetLabels() {
				svcLabels[k+"="+v] = true
			}
			ports := map[string]bool{}
			if list, _, _ := unstructured.NestedSlice(obj.Object, "spec", "ports"); list != nil {
				for _, p := range list {
					if m, ok := p.(map[string]any); ok {
						if name, _ := m["name"].(string); name != "" {
							ports[name] = true
						}
					}
				}
			}
			svcPorts[obj.GetNamespace()+"/"+obj.GetName()] = ports
		}
	}

	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(root, path)
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() != "ServiceMonitor" {
				continue
			}
			sel, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "selector", "matchLabels")
			if len(sel) == 0 {
				t.Errorf("%s: ServiceMonitor %s has an empty selector", rel, obj.GetName())
				continue
			}
			checked++
			for k, v := range sel {
				if !svcLabels[k+"="+v] {
					t.Errorf("%s: ServiceMonitor %s selects %s=%s, which no declared Service carries",
						rel, obj.GetName(), k, v)
				}
			}
			// Each endpoint port names a Service port on a Service this
			// monitor selects; a renamed port scrapes nothing.
			endpoints, _, _ := unstructured.NestedSlice(obj.Object, "spec", "endpoints")
			for _, e := range endpoints {
				m, ok := e.(map[string]any)
				if !ok {
					continue
				}
				portName, _ := m["port"].(string)
				if portName == "" {
					continue
				}
				found := false
				for key, ports := range svcPorts {
					parts := strings.SplitN(key, "/", 2)
					if len(parts) == 2 && parts[0] == obj.GetNamespace() && ports[portName] {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("%s: ServiceMonitor %s endpoint port %q names no port on any Service it selects in namespace %q",
						rel, obj.GetName(), portName, obj.GetNamespace())
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no ServiceMonitor found; the selector check passed vacuously")
	}
}

// TestServicesSelectAPodTemplate guards the silent-blackhole case: a
// Service whose selector matches no pod template in the tree gets no
// endpoints and no error anywhere. Leader-only selectors are the one
// deliberate exception: the webhook Service in deploy/manager.yaml selects
// a label the leader-election callback stamps on its own pod at runtime,
// so it matches the template only after that stamp. The template labels
// are checked with the runtime-stamped key/value pairs the controller
// writes (katamaran.io/leader=true, see setLeaderLabel) unioned in, and
// the check still fails if the static part of such a selector stops
// matching.
func TestServicesSelectAPodTemplate(t *testing.T) {
	root := repoRoot(t)
	type workload struct {
		namespace string
		labels    map[string]string
		rel       string
	}
	var workloads []workload
	// Labels stamped on a pod at runtime by code in this repo, keyed by the
	// workload they apply to. Keep in sync with setLeaderLabel.
	runtimeLabels := map[string]map[string]string{
		"katamaran-mgr": {"katamaran.io/leader": "true"},
	}
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(root, path)
		for _, obj := range decodeAll(t, path) {
			gvk := obj.GroupVersionKind()
			if crdGroupKinds[gvk.Group] {
				continue
			}
			var labels map[string]string
			switch obj.GetKind() {
			case "Pod":
				labels = obj.GetLabels()
			case "Deployment", "DaemonSet", "StatefulSet", "Job":
				labels, _, _ = unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
			case "CronJob":
				labels, _, _ = unstructured.NestedStringMap(obj.Object, "spec", "jobTemplate", "spec", "template", "metadata", "labels")
			default:
				continue
			}
			if extra, ok := runtimeLabels[obj.GetName()]; ok {
				merged := map[string]string{}
				for k, v := range labels {
					merged[k] = v
				}
				for k, v := range extra {
					merged[k] = v
				}
				labels = merged
			}
			workloads = append(workloads, workload{namespace: obj.GetNamespace(), labels: labels, rel: rel})
		}
	}
	if len(workloads) == 0 {
		t.Fatal("no pod template found; the selector check passed vacuously")
	}

	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(root, path)
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() != "Service" {
				continue
			}
			sel, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "selector")
			if len(sel) == 0 {
				continue // headless Selector-less Service: endpoints are manual
			}
			checked++
			found := false
			for _, w := range workloads {
				if w.namespace != obj.GetNamespace() {
					continue
				}
				match := true
				for k, v := range sel {
					if w.labels[k] != v {
						match = false
						break
					}
				}
				if match {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: Service %s selector %v matches no pod template in namespace %q",
					rel, obj.GetName(), sel, obj.GetNamespace())
			}
		}
	}
	if checked == 0 {
		t.Fatal("no selector-bearing Service found; the check passed vacuously")
	}
}

// TestWebhookServicesResolve guards the admission webhook's clientConfig:
// a service name/namespace/port that matches no declared Service sends
// admission traffic to a blackhole (or, with failurePolicy=Ignore, turns
// the webhook silently into a no-op).
func TestWebhookServicesResolve(t *testing.T) {
	root := repoRoot(t)
	services := map[string]map[string]bool{} // "ns/name" -> port numbers as strings
	for _, path := range manifestFiles(t) {
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() != "Service" {
				continue
			}
			ports := map[string]bool{}
			if list, _, _ := unstructured.NestedSlice(obj.Object, "spec", "ports"); list != nil {
				for _, p := range list {
					m, ok := p.(map[string]any)
					if !ok {
						continue
					}
					if n, ok := m["port"].(int64); ok {
						ports[fmt.Sprint(n)] = true
					}
				}
			}
			services[obj.GetNamespace()+"/"+obj.GetName()] = ports
		}
	}
	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(root, path)
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() != "ValidatingWebhookConfiguration" && obj.GetKind() != "MutatingWebhookConfiguration" {
				continue
			}
			webhooks, _, _ := unstructured.NestedSlice(obj.Object, "webhooks")
			for _, w := range webhooks {
				m, ok := w.(map[string]any)
				if !ok {
					continue
				}
				svc, found, _ := unstructured.NestedMap(m, "clientConfig", "service")
				if !found {
					continue
				}
				checked++
				name, _ := svc["name"].(string)
				ns, _ := svc["namespace"].(string)
				port := int64(443)
				if p, ok := svc["port"].(int64); ok {
					port = p
				}
				ports, ok := services[ns+"/"+name]
				if !ok {
					t.Errorf("%s: %s %s webhook references Service %s/%s, which no manifest declares",
						rel, obj.GetKind(), obj.GetName(), ns, name)
					continue
				}
				if !ports[fmt.Sprint(port)] {
					t.Errorf("%s: %s %s webhook references Service %s/%s port %d, which that Service does not declare",
						rel, obj.GetKind(), obj.GetName(), ns, name, port)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no webhook service reference found; the check passed vacuously")
	}
}

// TestInstallManifestsPinTheirNamespace checks that every object in the
// install manifests carries an explicit metadata.namespace. The applier's
// context then cannot decide where the workload lands: `kubectl -n foo apply
// -f deploy/manager.yaml` and `kubectl apply -n foo -f deploy/manager.yaml`
// produce the same objects, and a CRB subject's namespace cannot drift away
// from its ServiceAccount's.
func TestInstallManifestsPinTheirNamespace(t *testing.T) {
	root := repoRoot(t)
	clusterScoped := map[schema.GroupKind]bool{
		{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"}:                       true,
		{Group: "rbac.authorization.k8s.io", Kind: "ClusterRoleBinding"}:                true,
		{Group: "apiextensions.k8s.io", Kind: "CustomResourceDefinition"}:               true,
		{Group: "admissionregistration.k8s.io", Kind: "ValidatingWebhookConfiguration"}: true,
		{Group: "node.k8s.io", Kind: "RuntimeClass"}:                                    true,
	}

	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(root, path)
		if !strings.HasPrefix(rel, "deploy"+string(filepath.Separator)) {
			continue
		}
		for _, obj := range decodeAll(t, path) {
			gk := schema.GroupKind{Group: obj.GroupVersionKind().Group, Kind: obj.GetKind()}
			if clusterScoped[gk] {
				if obj.GetNamespace() != "" {
					t.Errorf("%s: cluster-scoped %s %s declares namespace %q",
						rel, gk.Kind, obj.GetName(), obj.GetNamespace())
				}
				continue
			}
			if obj.GetNamespace() == "" {
				t.Errorf("%s: %s %s has no metadata.namespace, so the applier's context decides where it lands",
					rel, gk.Kind, obj.GetName())
			}
		}
	}
}

// TestRoleRefsResolve checks that every RoleBinding's roleRef names an object
// the tree actually declares, and that each subject's namespace matches the
// ServiceAccount it names. A dangling roleRef leaves the binding in place
// granting nothing, which reads as a working install.
func TestRoleRefsResolve(t *testing.T) {
	root := repoRoot(t)
	roles := map[schema.GroupKind]map[string]bool{
		{Group: "rbac.authorization.k8s.io", Kind: "Role"}:        {},
		{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"}: {},
	}
	accounts := map[string]string{} // "ns/name" -> declaring file

	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(root, path)
		for _, obj := range decodeAll(t, path) {
			gk := schema.GroupKind{Group: obj.GroupVersionKind().Group, Kind: obj.GetKind()}
			switch gk {
			case schema.GroupKind{Group: "rbac.authorization.k8s.io", Kind: "Role"},
				schema.GroupKind{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"}:
				roles[gk][obj.GetName()] = true
			case schema.GroupKind{Kind: "ServiceAccount"}:
				accounts[obj.GetNamespace()+"/"+obj.GetName()] = rel
			}
		}
	}

	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(root, path)
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() != "RoleBinding" && obj.GetKind() != "ClusterRoleBinding" {
				continue
			}
			ref, _, _ := unstructured.NestedString(obj.Object, "roleRef", "name")
			refKind, _, _ := unstructured.NestedString(obj.Object, "roleRef", "kind")
			gk := schema.GroupKind{Group: "rbac.authorization.k8s.io", Kind: refKind}
			byKind, ok := roles[gk]
			if !ok {
				t.Errorf("%s: %s %s binds roleRef kind %q, which is not a Role or ClusterRole",
					rel, obj.GetKind(), obj.GetName(), refKind)
				continue
			}
			if !byKind[ref] {
				t.Errorf("%s: %s %s binds %s %q, which no manifest in the tree declares",
					rel, obj.GetKind(), obj.GetName(), refKind, ref)
			}

			subjects, _, _ := unstructured.NestedSlice(obj.Object, "subjects")
			for _, s := range subjects {
				m, ok := s.(map[string]any)
				if !ok {
					continue
				}
				if kind, _ := m["kind"].(string); kind != "ServiceAccount" {
					continue
				}
				name, _ := m["name"].(string)
				ns, _ := m["namespace"].(string)
				if ns == "" {
					t.Errorf("%s: %s %s binds ServiceAccount %q with no namespace",
						rel, obj.GetKind(), obj.GetName(), name)
					continue
				}
				if _, ok := accounts[ns+"/"+name]; !ok {
					t.Errorf("%s: %s %s binds ServiceAccount %s/%s, which no manifest declares",
						rel, obj.GetKind(), obj.GetName(), ns, name)
				}
			}
		}
	}
}
