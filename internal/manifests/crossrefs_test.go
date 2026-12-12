package manifests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestScriptManifestsPinTheirNamespace extends the install pin to the
// per-test scratch pods and the inline heredoc pods in the driver
// scripts. Those files carry no namespace flag (-n) at apply time, so
// the applier's context decides where the pod lands: e2e.sh then reads
// kata-src back without -n and submits a default/kata-src Migration,
// which the controller rejects when the pod landed elsewhere because
// spec.sourcePod.namespace must equal the CR's. Pinning default in
// the manifest makes -n-less apply land where the script reads it.
func TestScriptManifestsPinTheirNamespace(t *testing.T) {
	root := testutil.RepoRoot(t)
	checked := 0
	for _, dir := range []string{"scripts/manifests", "scripts"} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			name := e.Name()
			if dir == "scripts" && !strings.HasSuffix(name, ".sh") {
				continue
			}
			if dir == "scripts/manifests" && !strings.HasSuffix(name, ".yaml") {
				continue
			}
			path := filepath.Join(root, dir, name)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			text := string(raw)
			for _, probe := range []string{
				"kind: Pod\nmetadata:\n  name: kata-test\n",
				"kind: Migration\nmetadata:\n  name: ${MIG_NAME}\n",
			} {
				if strings.Contains(text, probe) {
					checked++
					if !strings.Contains(text, probe+"  namespace: default\n") {
						t.Errorf("%s: inline %s does not pin namespace: default",
							filepath.Join(dir, name), probe)
					}
				}
			}
			if dir == "scripts/manifests" {
				for _, obj := range decodeAll(t, path) {
					gk := schema.GroupKind{Group: obj.GroupVersionKind().Group, Kind: obj.GetKind()}
					if gk.Group == "kind.x-k8s.io" {
						continue
					}
					checked++
					if obj.GetNamespace() != "default" {
						t.Errorf("%s: %s %s has namespace %q, want default (the harness reads it back without -n)",
							filepath.Join(dir, name), obj.GetKind(), obj.GetName(), obj.GetNamespace())
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no script manifest checked; the namespace pin passed vacuously")
	}
}

// TestAdoptionRuntimeClassesResolve pins every RuntimeClass name the
// reconciler can stamp on an adoption pod to a RuntimeClass manifest in
// the tree. createAdoptionPod stamps katamaran-adopted when that class
// is installed and kata-qemu otherwise; a rename on either side would
// leave adoption pods Pending on a class that can never resolve, with
// no apply-time error. kata-qemu itself is cluster-provided (Kata
// install), so only the adopting class declared here is pinned.
func TestAdoptionRuntimeClassesResolve(t *testing.T) {
	root := testutil.RepoRoot(t)
	src, err := os.ReadFile(filepath.Join(root, "internal", "controller", "reconciler.go"))
	if err != nil {
		t.Fatalf("read reconciler.go: %v", err)
	}
	if !strings.Contains(string(src), "adoptionRuntimeClass") {
		t.Fatal("reconciler.go no longer resolves the adoption RuntimeClass; update this test with the code")
	}

	declared := map[string]string{}
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(root, path)
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() == "RuntimeClass" {
				declared[obj.GetName()] = filepath.Join(rel)
			}
		}
	}
	if got := declared["katamaran-adopted"]; got != filepath.Join("config", "crd", "runtimeclass-adopted.yaml") {
		t.Errorf("RuntimeClass katamaran-adopted declared in %q, want config/crd/runtimeclass-adopted.yaml; createAdoptionPod stamps it on adoption pods", got)
	}
	handlerChecked := false
	for _, path := range manifestFiles(t) {
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() != "RuntimeClass" || obj.GetName() != "katamaran-adopted" {
				continue
			}
			handlerChecked = true
			handler, _, _ := unstructured.NestedString(obj.Object, "handler")
			if handler != "katamaran-adopted" {
				t.Errorf("RuntimeClass katamaran-adopted handler = %q, want katamaran-adopted (shim binary containerd-shim-katamaran-adopted-v2)", handler)
			}
		}
	}
	if !handlerChecked {
		t.Error("no RuntimeClass katamaran-adopted manifest checked; handler pin passed vacuously")
	}
}

// TestMgrLeaderLabelRBACMatchesWebhookSelector pins the runtime half of
// the webhook Service selector: cmd/katamaran-mgr stamps
// katamaran.io/leader=true on its own pod (setLeaderLabel, pods patch
// verb on its own pod). If the stamp loses `patch` on pods, the
// webhook Service silently routes admission traffic nowhere.
func TestMgrLeaderLabelRBACMatchesWebhookSelector(t *testing.T) {
	root := testutil.RepoRoot(t)
	mainSrc, err := os.ReadFile(filepath.Join(root, "cmd", "katamaran-mgr", "main.go"))
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	if !strings.Contains(string(mainSrc), "Pods(namespace).Patch") ||
		!strings.Contains(string(mainSrc), "katamaran.io/leader") {
		t.Fatal("setLeaderLabel no longer patches katamaran.io/leader; update this test with the code")
	}

	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(root, path)
		if rel != filepath.Join("deploy", "manager.yaml") {
			continue
		}
		for _, obj := range decodeAll(t, path) {
			if obj.GetKind() != "ClusterRole" || obj.GetName() != "katamaran-mgr" {
				continue
			}
			rules, _, _ := unstructured.NestedSlice(obj.Object, "rules")
			for _, rule := range rules {
				m, ok := rule.(map[string]any)
				if !ok {
					continue
				}
				res, _ := m["resources"].([]any)
				for _, r := range res {
					if s, ok := r.(string); ok && s == "pods" {
						verbs, _ := m["verbs"].([]any)
						for _, v := range verbs {
							if vs, ok := v.(string); ok && vs == "patch" {
								checked++
							}
						}
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Error("deploy/manager.yaml ClusterRole katamaran-mgr grants no pods/patch, but setLeaderLabel needs it to stamp the webhook selector")
	}
}

// TestMultiContainerPodsNameADefaultContainer pins
// kubectl.kubernetes.io/default-container as a pod-template annotation
// (where kubectl reads it) on every multi-container workload, and
// rejects it under labels: a label with that key is inert, so
// `kubectl logs`/`exec` silently still require -c on the node-agent pod.
func TestMultiContainerPodsNameADefaultContainer(t *testing.T) {
	const key = "kubectl.kubernetes.io/default-container"
	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			var containers []any
			var labels, annotations map[string]string
			switch obj.GetKind() {
			case "Pod":
				labels = obj.GetLabels()
				annotations = obj.GetAnnotations()
				containers, _, _ = unstructured.NestedSlice(obj.Object, "spec", "containers")
			case "Deployment", "DaemonSet", "StatefulSet", "Job":
				labels, _, _ = unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
				annotations, _, _ = unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "annotations")
				containers, _, _ = unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
			default:
				continue
			}
			if _, bad := labels[key]; bad {
				t.Errorf("%s: %s %s carries %s as a label; kubectl reads it from pod annotations only",
					rel, obj.GetKind(), obj.GetName(), key)
			}
			if len(containers) < 2 {
				continue
			}
			checked++
			want := annotations[key]
			found := false
			for _, c := range containers {
				if m, ok := c.(map[string]any); ok {
					if name, _ := m["name"].(string); name == want {
						found = true
					}
				}
			}
			if !found {
				t.Errorf("%s: %s %s has %d containers but annotation %s=%q names none of them; kubectl logs/exec require -c",
					rel, obj.GetKind(), obj.GetName(), len(containers), key, want)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no multi-container workload found; the default-container check passed vacuously")
	}
}

// TestMgrLeaseGrantIsNamespaced pins the leader-election grant to
// kube-system: a cluster-wide grant would let the mgr SA acquire a
// Lease (named anything) in every namespace. The Role carries
// get/update pinned to the katamaran-mgr Lease name plus a bare
// create (resourceNames does not restrict create), and no ClusterRole
// rule in manager.yaml may grant leases.
func TestMgrLeaseGrantIsNamespaced(t *testing.T) {
	root := testutil.RepoRoot(t)
	namespaced, cluster := 0, 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(root, path)
		if rel != filepath.Join("deploy", "manager.yaml") {
			continue
		}
		for _, obj := range decodeAll(t, path) {
			rules, _, _ := unstructured.NestedSlice(obj.Object, "rules")
			for _, rule := range rules {
				m, ok := rule.(map[string]any)
				if !ok {
					continue
				}
				res, _ := m["resources"].([]any)
				for _, r := range res {
					if s, ok := r.(string); !ok || s != "leases" {
						continue
					}
					switch obj.GetKind() {
					case "Role":
						if obj.GetName() == "katamaran-mgr-leader-election" && obj.GetNamespace() == "kube-system" {
							namespaced++
							verbs, _ := m["verbs"].([]any)
							for _, v := range verbs {
								if vs, ok := v.(string); ok && vs == "create" {
									if _, pinned := m["resourceNames"]; pinned {
										t.Errorf("%s: Role %s create rule carries resourceNames, which the apiserver ignores for create",
											rel, obj.GetName())
									}
								}
							}
						}
					case "ClusterRole":
						cluster++
					}
				}
			}
		}
	}
	if namespaced == 0 {
		t.Error("no namespaced katamaran-mgr-leader-election Role rule grants leases in kube-system")
	}
	if cluster > 0 {
		t.Errorf("ClusterRole in deploy/manager.yaml grants leases in every namespace (%d rules); leader election must stay in the namespaced Role", cluster)
	}
}
