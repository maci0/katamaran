package manifests

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// selectorMatches reports whether a label selector (matchLabels plus
// matchExpressions) could select a pod carrying labels.
func selectorMatches(sel map[string]any, labels map[string]string) bool {
	if sel == nil {
		return true
	}
	ml, _, _ := unstructured.NestedStringMap(sel, "matchLabels")
	for k, v := range ml {
		if labels[k] != v {
			return false
		}
	}
	exprs, _, _ := unstructured.NestedSlice(sel, "matchExpressions")
	for _, e := range exprs {
		m, ok := e.(map[string]any)
		if !ok {
			return false
		}
		key, _, _ := unstructured.NestedString(m, "key")
		op, _, _ := unstructured.NestedString(m, "operator")
		vals, _, _ := unstructured.NestedStringSlice(m, "values")
		val, present := labels[key]
		switch op {
		case "In":
			found := false
			for _, v := range vals {
				if present && val == v {
					found = true
				}
			}
			if !found {
				return false
			}
		case "NotIn":
			for _, v := range vals {
				if present && val == v {
					return false
				}
			}
		case "Exists":
			if !present {
				return false
			}
		case "DoesNotExist":
			if present {
				return false
			}
		}
	}
	return true
}

type podTemplate struct {
	namespace string
	labels    map[string]string
	spec      map[string]any
	rel       string
	kind      string
	name      string
}

// podTemplates returns every pod template (and bare Pod) in the tree.
func podTemplates(t *testing.T) []podTemplate {
	t.Helper()
	var out []podTemplate
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() == "Pod" {
				spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
				out = append(out, podTemplate{obj.GetNamespace(), obj.GetLabels(), spec, rel, obj.GetKind(), obj.GetName()})
				continue
			}
			if obj.GetKind() != "Deployment" && obj.GetKind() != "DaemonSet" &&
				obj.GetKind() != "StatefulSet" && obj.GetKind() != "Job" && obj.GetKind() != "CronJob" {
				continue
			}
			prefix := []string{"spec", "template"}
			if obj.GetKind() == "CronJob" {
				prefix = []string{"spec", "jobTemplate", "spec", "template"}
			}
			labels, _, _ := unstructured.NestedStringMap(obj.Object, append(prefix, "metadata", "labels")...)
			spec, _, _ := unstructured.NestedMap(obj.Object, append(prefix, "spec")...)
			out = append(out, podTemplate{obj.GetNamespace(), labels, spec, rel, obj.GetKind(), obj.GetName()})
		}
	}
	return out
}

// TestServiceTargetPortsResolve pins named targetPorts: a Service whose
// targetPort names a container port no selected pod declares routes to
// nothing, with the same silence as a bad selector (which
// TestServicesSelectAPodTemplate covers). The webhook Service is the one
// deliberate static miss: it selects katamaran.io/leader=true, a label
// stamped at runtime by setLeaderLabel, so its template is checked with
// that stamp unioned in (mirroring TestServicesSelectAPodTemplate).
func TestServiceTargetPortsResolve(t *testing.T) {
	templates := podTemplates(t)
	if len(templates) == 0 {
		t.Fatal("no pod templates found; the targetPort check passed vacuously")
	}
	runtimeLabels := map[string]map[string]string{
		"katamaran-mgr": {"katamaran.io/leader": "true"},
	}
	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() != "Service" {
				continue
			}
			sel, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "selector")
			if len(sel) == 0 {
				continue // selector-less Service: endpoints are manual
			}
			ports, _, _ := unstructured.NestedSlice(obj.Object, "spec", "ports")
			for _, p := range ports {
				pm, ok := p.(map[string]any)
				if !ok {
					continue
				}
				tp, isStr := pm["targetPort"].(string)
				if !isStr || tp == "" {
					continue
				}
				checked++
				found := false
				for _, tmpl := range templates {
					if tmpl.namespace != obj.GetNamespace() {
						continue
					}
					labels := tmpl.labels
					if extra, ok := runtimeLabels[tmpl.name]; ok {
						merged := map[string]string{}
						for k, v := range labels {
							merged[k] = v
						}
						for k, v := range extra {
							merged[k] = v
						}
						labels = merged
					}
					match := true
					for k, v := range sel {
						if labels[k] != v {
							match = false
							break
						}
					}
					if !match {
						continue
					}
					containers, _, _ := unstructured.NestedSlice(tmpl.spec, "containers")
					for _, c := range containers {
						cm, ok := c.(map[string]any)
						if !ok {
							continue
						}
						cports, _, _ := unstructured.NestedSlice(cm, "ports")
						for _, cp := range cports {
							cpm, ok := cp.(map[string]any)
							if !ok {
								continue
							}
							if n, _ := cpm["name"].(string); n == tp {
								found = true
							}
						}
					}
				}
				if !found {
					t.Errorf("%s: Service %s targetPort %q names no container port on any selected pod in namespace %q",
						rel, obj.GetName(), tp, obj.GetNamespace())
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no named targetPort found; the check passed vacuously")
	}
}

// TestPDBAndAffinitySelectorsMatchATemplate pins the selectors that gate
// voluntary disruption and placement: a PDB matching no pod protects
// nothing (drain proceeds as if unguarded), and a podAntiAffinity term
// naming labels no peer carries never spreads. Both fail silently.
func TestPDBAndAffinitySelectorsMatchATemplate(t *testing.T) {
	templates := podTemplates(t)
	if len(templates) == 0 {
		t.Fatal("no pod templates found; the selector check passed vacuously")
	}
	matchesAny := func(ns string, sel map[string]any) bool {
		for _, tmpl := range templates {
			if tmpl.namespace == ns && selectorMatches(sel, tmpl.labels) {
				return true
			}
		}
		return false
	}
	pdbChecked, affChecked := 0, 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() == "PodDisruptionBudget" {
				sel, found, _ := unstructured.NestedMap(obj.Object, "spec", "selector")
				if !found {
					t.Errorf("%s: PodDisruptionBudget %s has no selector; it protects no pod", rel, obj.GetName())
					continue
				}
				pdbChecked++
				if !matchesAny(obj.GetNamespace(), sel) {
					t.Errorf("%s: PodDisruptionBudget %s selector matches no pod template in namespace %q; it protects nothing",
						rel, obj.GetName(), obj.GetNamespace())
				}
			}
			for _, tmpl := range templates {
				if tmpl.rel != rel || tmpl.name != obj.GetName() || tmpl.kind != obj.GetKind() {
					continue
				}
				for _, key := range []string{"podAffinity", "podAntiAffinity"} {
					for _, listKey := range []string{"requiredDuringSchedulingIgnoredDuringExecution", "preferredDuringSchedulingIgnoredDuringExecution"} {
						list, _, _ := unstructured.NestedSlice(tmpl.spec, "affinity", key, listKey)
						for _, item := range list {
							im, ok := item.(map[string]any)
							if !ok {
								continue
							}
							term, _, _ := unstructured.NestedMap(im, "podAffinityTerm")
							if term == nil {
								term = im
							}
							sel, found, _ := unstructured.NestedMap(term, "labelSelector")
							if !found {
								continue
							}
							ns := obj.GetNamespace()
							if nsOverride, _, _ := unstructured.NestedString(term, "namespace"); nsOverride != "" {
								ns = nsOverride
							}
							affChecked++
							if !matchesAny(ns, sel) {
								t.Errorf("%s: %s %s %s selector matches no pod template in namespace %q; the term never applies",
									rel, obj.GetKind(), obj.GetName(), key, ns)
							}
						}
					}
				}
			}
		}
	}
	if pdbChecked == 0 {
		t.Fatal("no PodDisruptionBudget found; the check passed vacuously")
	}
	if affChecked == 0 {
		t.Fatal("no pod (anti-)affinity selector found; the check passed vacuously")
	}
}

// TestVolumeMountsResolveToVolumes pins the mount/volume pair inside every
// pod spec: a volumeMount naming a volume the pod never declares fails
// pod creation. env valueFrom refs are pinned here too where they exist:
// a secretKeyRef/configMapKeyRef naming a key no Secret/ConfigMap in the
// tree declares fails at pod start, not at apply.
func TestVolumeMountsResolveToVolumes(t *testing.T) {
	templates := podTemplates(t)
	if len(templates) == 0 {
		t.Fatal("no pod templates found; the volume check passed vacuously")
	}
	cmKeys := map[string]map[string]bool{}
	secKeys := map[string]map[string]bool{}
	for _, path := range manifestFiles(t) {
		for _, obj := range decodeAll(t, path) {
			var dst map[string]map[string]bool
			switch obj.GetKind() {
			case "ConfigMap":
				dst = cmKeys
			case "Secret":
				dst = secKeys
			default:
				continue
			}
			keys := map[string]bool{}
			data, _, _ := unstructured.NestedStringMap(obj.Object, "data")
			for k := range data {
				keys[k] = true
			}
			bd, _, _ := unstructured.NestedMap(obj.Object, "data")
			for k := range bd {
				keys[k] = true
			}
			sd, _, _ := unstructured.NestedStringMap(obj.Object, "stringData")
			for k := range sd {
				keys[k] = true
			}
			dst[obj.GetNamespace()+"/"+obj.GetName()] = keys
		}
	}
	checked := 0
	for _, tmpl := range templates {
		volumes := map[string]bool{}
		rawVols, _, _ := unstructured.NestedSlice(tmpl.spec, "volumes")
		for _, v := range rawVols {
			if vm, ok := v.(map[string]any); ok {
				if n, _ := vm["name"].(string); n != "" {
					volumes[n] = true
				}
			}
		}
		for _, listName := range []string{"containers", "initContainers", "ephemeralContainers"} {
			cs, _, _ := unstructured.NestedSlice(tmpl.spec, listName)
			for _, c := range cs {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				cname, _ := cm["name"].(string)
				checked++
				mounts, _, _ := unstructured.NestedSlice(cm, "volumeMounts")
				for _, m := range mounts {
					mm, ok := m.(map[string]any)
					if !ok {
						continue
					}
					mn, _ := mm["name"].(string)
					if !volumes[mn] {
						t.Errorf("%s: %s %s container %q mounts volume %q, which the pod spec never declares",
							tmpl.rel, tmpl.kind, tmpl.name, cname, mn)
					}
				}
				envs, _, _ := unstructured.NestedSlice(cm, "env")
				for _, e := range envs {
					em, ok := e.(map[string]any)
					if !ok {
						continue
					}
					vf, _, _ := unstructured.NestedMap(em, "valueFrom")
					if vf == nil {
						continue
					}
					if ref, found, _ := unstructured.NestedMap(vf, "secretKeyRef"); found {
						name, _, _ := unstructured.NestedString(ref, "name")
						key, _, _ := unstructured.NestedString(ref, "key")
						if keys, ok := secKeys[tmpl.namespace+"/"+name]; !ok || !keys[key] {
							t.Errorf("%s: %s %s container %q env secretKeyRef %s/%s names a key no Secret in the tree declares",
								tmpl.rel, tmpl.kind, tmpl.name, cname, tmpl.namespace, name+"/"+key)
						}
					}
					if ref, found, _ := unstructured.NestedMap(vf, "configMapKeyRef"); found {
						name, _, _ := unstructured.NestedString(ref, "name")
						key, _, _ := unstructured.NestedString(ref, "key")
						if keys, ok := cmKeys[tmpl.namespace+"/"+name]; !ok || !keys[key] {
							t.Errorf("%s: %s %s container %q env configMapKeyRef %s/%s names a key no ConfigMap in the tree declares",
								tmpl.rel, tmpl.kind, tmpl.name, cname, cmKeysLabel(tmpl.namespace, name), key)
						}
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no container checked; the volume check passed vacuously")
	}
}

func cmKeysLabel(ns, name string) string { return ns + "/" + name }

// TestJobsAreBoundedAndUniquelyNamed pins the Job lifecycle floor:
// every Job carries backoffLimit, activeDeadlineSeconds and
// ttlSecondsAfterFinished (an unbounded Job runs, and its finished
// pods accumulate, forever), and no two manifests declare the same
// (kind, namespace, name): two files emitting one object make
// apply/teardown ordering decide the winner. Template Jobs are the one
// repeatable shape — their names carry ${JOB_SUFFIX} — so they are
// checked for the suffix instead of literal uniqueness.
func TestJobsAreBoundedAndUniquelyNamed(t *testing.T) {
	type identity struct{ kind, ns, name string }
	owners := map[identity][]string{}
	jobChecked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			if crdGroupKinds[obj.GroupVersionKind().Group] {
				continue
			}
			if obj.GetKind() == "Job" {
				jobChecked++
				for _, field := range []string{"backoffLimit", "activeDeadlineSeconds", "ttlSecondsAfterFinished"} {
					if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", field); !found {
						t.Errorf("%s: Job %s has no spec.%s; finished Jobs accumulate without bound",
							rel, obj.GetName(), field)
					}
				}
				if !strings.Contains(obj.GetName(), "${JOB_SUFFIX}") {
					t.Errorf("%s: Job %s has a fixed name; the immutable Job spec makes a re-run collide with the completed object",
						rel, obj.GetName())
				}
			}
			if strings.Contains(obj.GetName(), "${") {
				continue
			}
			id := identity{obj.GetKind(), obj.GetNamespace(), obj.GetName()}
			owners[id] = append(owners[id], rel)
		}
	}
	if jobChecked == 0 {
		t.Fatal("no Job found; the bounds check passed vacuously")
	}
	for id, files := range owners {
		if len(files) > 1 {
			t.Errorf("%s %s/%s is declared by %d files (%s); it needs exactly one owner",
				id.kind, id.ns, id.name, len(files), strings.Join(files, ", "))
		}
	}
}

// TestWorkloadSelectorsAreTemplateSubsets pins the immutable-field trap:
// spec.selector of a Deployment/DaemonSet/StatefulSet can never change
// after creation, and every selector term must already hold on the pod
// template or the apply fails (or, after a template-label rename the
// selector was not updated with, new pods are orphaned). A selector that
// is not a subset of the template it selects is that rename mid-flight.
func TestWorkloadSelectorsAreTemplateSubsets(t *testing.T) {
	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			switch obj.GetKind() {
			case "Deployment", "DaemonSet", "StatefulSet":
			default:
				continue
			}
			sel, found, _ := unstructured.NestedMap(obj.Object, "spec", "selector")
			if !found {
				t.Errorf("%s: %s %s has no spec.selector", rel, obj.GetKind(), obj.GetName())
				continue
			}
			labels, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
			checked++
			if !selectorMatches(sel, labels) {
				t.Errorf("%s: %s %s spec.selector %v is not satisfied by its pod template labels %v; the selector is immutable, so this apply can never converge",
					rel, obj.GetKind(), obj.GetName(), sel, labels)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no templated workload found; the selector-subset check passed vacuously")
	}
}
