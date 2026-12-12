package manifests

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// probeExemptContainers carry no probeable surface: the pause
// placeholder (scripts/manifests/pod-*.yaml) ships no shell for an exec
// probe and listens on no port for a tcpSocket probe, so any probe
// would fail liveness and restart-loop the sandbox holder. It is a
// Kata sandbox placeholder, not a workload with health to report.
var probeExemptContainers = map[string]map[string]bool{
	"scripts/manifests/pod-dest.yaml": {"pause": true},
	"scripts/manifests/pod-src.yaml":  {"pause": true},
}

// privilegedContainers are the node-control containers that must stay
// privileged: the migration Jobs and the DaemonSet node-setup init
// container. Everywhere else a privileged container is a finding. They
// are keyed by manifest file so a new privileged container cannot hide
// behind an unrelated name in another file.
var privilegedContainers = map[string]map[string]bool{
	"internal/orchestrator/templates/job-source.yaml": {"load-modules": true, "katamaran": true},
	"internal/orchestrator/templates/job-dest.yaml":   {"load-modules": true, "katamaran": true},
	"deploy/daemonset.yaml":                           {"node-setup": true},
	"scripts/manifests/nfs-server.yaml":               {"nfs-server": true},
}

// probeExemptContainers are long-running pause fixtures with no probe
// surface: the pause image ships only the /pause binary (no shell for
// exec, no listening socket for tcp/http/grpc), so no probe can ever
// succeed. Their Ready condition defaults to container-started, which
// is exactly what the e2e/sweep harnesses wait on for kata-src and
// mig-helper. Keyed by file like the allowlists above.
//
// runAsRootContainers are non-privileged containers that must start as
// root by design: the demo nginx master binds :80 (see
// demo/nginx-kata.yaml) and the DaemonSet keepalive removes root-owned
// host binaries on teardown. Setting runAsNonRoot on either breaks the
// workload; the entry documents the deliberate choice.
var runAsRootContainers = map[string]map[string]bool{
	"demo/nginx-kata.yaml":  {"nginx": true},
	"deploy/daemonset.yaml": {"keepalive": true},
}

// writableRootFSContainers are non-privileged containers that must keep a
// writable root filesystem by design: the demo/minikube-test nginx writes
// its pid and temp bodies under /var/cache/nginx. Every other
// non-privileged container must declare readOnlyRootFilesystem: true;
// writable paths they need go through volumes (the factory socket dir and
// the pause holders' mounts), not the container layer.
var writableRootFSContainers = map[string]map[string]bool{
	"demo/nginx-kata.yaml": {"nginx": true},
}

// capabilitiesAddAllowlist names the capabilities a non-privileged
// container may add, keyed by file+name like privilegedContainers: each
// entry documents why the default set is insufficient (nginx master binds
// :80 and drops privileges for workers). A new `add` anywhere else fails
// here instead of silently widening a container's capability set.
var capabilitiesAddAllowlist = map[string]map[string][]string{
	"demo/nginx-kata.yaml": {"nginx": {"CHOWN", "NET_BIND_SERVICE", "SETGID", "SETUID"}},
}

// TestWorkloadsDeclareHardening pins the container-native floor: every
// container in the tree has resource requests and limits, an
// allowPrivilegeEscalation=false securityContext, a seccomp profile
// (pod- or container-level), capabilities.drop: ["ALL"], and
// readOnlyRootFilesystem: true. Privileged containers are allowlisted
// above; the node-agent image (deploy/daemonset.yaml keepalive/factory,
// root by design) opts out of runAsNonRoot. A workload that lacks the
// floor schedules as zero-resource and runs with default privileges.
func TestWorkloadsDeclareHardening(t *testing.T) {
	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			var podSpec map[string]any
			var lists []string
			switch obj.GetKind() {
			case "Pod":
				spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
				podSpec = spec
				lists = []string{"containers", "initContainers"}
			case "Deployment", "DaemonSet", "StatefulSet", "Job":
				spec, _, _ := unstructured.NestedMap(obj.Object, "spec", "template", "spec")
				podSpec = spec
				lists = []string{"containers", "initContainers"}
			default:
				continue
			}
			if podSpec == nil {
				continue
			}
			podSC, _, _ := unstructured.NestedMap(podSpec, "securityContext")
			for _, listName := range lists {
				raw, _, _ := unstructured.NestedSlice(podSpec, listName)
				for i, item := range raw {
					c, ok := item.(map[string]any)
					if !ok {
						continue
					}
					checked++
					name, _ := c["name"].(string)
					where := fmt.Sprintf("%s: %s %s %s[%d] (%s)", rel, obj.GetKind(), obj.GetName(), listName, i, name)
					privileged := privilegedContainers[rel][name]
					csc, _, _ := unstructured.NestedMap(c, "securityContext")
					if csc == nil {
						csc = map[string]any{}
					}
					if v, _ := csc["privileged"].(bool); v && !privileged {
						t.Errorf("%s: container is privileged without an allowlist entry", where)
					}
					// The node-agent image runs as root by design (see
					// Dockerfile "No USER:" rationale). Its keepalive and
					// factory containers are the only non-allowlisted
					// root containers in the tree.
					nodeAgentRoot := rel == "deploy/daemonset.yaml" && name == "factory"
					if !privileged && !nodeAgentRoot && !runAsRootContainers[rel][name] {
						if v, ok := csc["runAsNonRoot"].(bool); !ok || !v {
							if pv, ok := podSC["runAsNonRoot"].(bool); !ok || !pv {
								t.Errorf("%s: runAsNonRoot not true at pod or container level", where)
							}
						}
					}
					if v, ok := csc["allowPrivilegeEscalation"].(bool); !privileged && (!ok || v) {
						t.Errorf("%s: allowPrivilegeEscalation not false", where)
					}
					// Privileged containers are exempt from the seccomp
					// floor: a privileged container runs with
					// CAP_SYS_ADMIN and the default profile does not
					// apply to it, so declaring one would be decoration.
					// The allowlist above is what keeps this exemption
					// from hiding a new privileged container.
					if !privileged {
						if _, ok := csc["seccompProfile"]; !ok {
							if _, ok := podSC["seccompProfile"]; !ok {
								t.Errorf("%s: no seccompProfile at pod or container level", where)
							}
						}
						dropsALL := false
						if drops, found, _ := unstructured.NestedSlice(csc, "capabilities", "drop"); found {
							for _, d := range drops {
								if ds, _ := d.(string); ds == "ALL" {
									dropsALL = true
								}
							}
						}
						if !dropsALL {
							t.Errorf("%s: capabilities.drop does not include ALL; default capabilities widen the attack surface", where)
						}
						if adds, found, _ := unstructured.NestedSlice(csc, "capabilities", "add"); found && len(adds) > 0 {
							allowed := capabilitiesAddAllowlist[rel][name]
							got := make([]string, 0, len(adds))
							for _, a := range adds {
								if s, _ := a.(string); s != "" {
									got = append(got, s)
								}
							}
							mismatch := len(got) != len(allowed)
							if !mismatch {
								for i, s := range got {
									if s != allowed[i] {
										mismatch = true
										break
									}
								}
							}
							if mismatch {
								t.Errorf("%s: capabilities.add %v not in the documented allowlist %v; add an entry with a reason or drop the capability", where, got, allowed)
							}
						}
						if !writableRootFSContainers[rel][name] {
							if v, ok := csc["readOnlyRootFilesystem"].(bool); !ok || !v {
								t.Errorf("%s: readOnlyRootFilesystem not true; writable paths belong on volumes", where)
							}
						}
					}
					res, _, _ := unstructured.NestedMap(c, "resources")
					for _, part := range []string{"requests", "limits"} {
						m, _, _ := unstructured.NestedMap(res, part)
						if len(m) == 0 {
							t.Errorf("%s: resources.%s absent", where, part)
						}
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no containers checked; the hardening check passed vacuously")
	}
}

// TestPodsWithoutAPIServerMountNoToken pins the token floor for pods
// that never call the apiserver: without automountServiceAccountToken:
// false they carry the default SA token, a credential a pause holder,
// an NFS daemon, or a demo nginx has no use for. Workloads linked to
// a dedicated SA above (dashboard, mgr, migration Jobs) are exempt:
// they reconcile and submit Jobs through the apiserver. Keyed by
// manifest file so a new token-free pod cannot hide behind a name.
func TestPodsWithoutAPIServerMountNoToken(t *testing.T) {
	tokenFreePods := map[string]map[string]bool{
		"deploy/daemonset.yaml":             {"katamaran-deploy": true},
		"scripts/manifests/pod-src.yaml":    {"kata-src": true},
		"scripts/manifests/pod-dest.yaml":   {"mig-helper": true},
		"scripts/manifests/nfs-server.yaml": {"nfs-server": true},
		"demo/nginx-kata.yaml":              {"nginx-kata": true},
	}
	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		if _, ok := tokenFreePods[rel]; !ok {
			continue
		}
		for _, obj := range decodeAll(t, path) {
			var podSpec map[string]any
			switch obj.GetKind() {
			case "Pod":
				if !tokenFreePods[rel][obj.GetName()] {
					continue
				}
				podSpec, _, _ = unstructured.NestedMap(obj.Object, "spec")
			case "DaemonSet":
				if !tokenFreePods[rel][obj.GetName()] {
					continue
				}
				podSpec, _, _ = unstructured.NestedMap(obj.Object, "spec", "template", "spec")
			default:
				continue
			}
			checked++
			if v, found, _ := unstructured.NestedBool(podSpec, "automountServiceAccountToken"); !found || v {
				t.Errorf("%s: %s %s does not set automountServiceAccountToken: false; it mounts the default SA token it never uses",
					rel, obj.GetKind(), obj.GetName())
			}
		}
	}
	if checked != len(tokenFreePods) {
		t.Fatalf("checked %d token-free pods, want %d declared; a fixture was renamed or dropped",
			checked, len(tokenFreePods))
	}
	raw, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), "scripts", "minikube-test.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{
		"automountServiceAccountToken: false",
		"terminationGracePeriodSeconds: 30",
		"livenessProbe:",
		"readinessProbe:",
		"preStop:",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("scripts/minikube-test.sh: kata-test pod lacks %q", want)
		}
	}
}

// TestWorkloadsDeclareRecommendedLabels pins the standard-label floor:
// every workload object carries app.kubernetes.io/name, version,
// component, part-of and managed-by on metadata and (for pod templates)
// on template labels, so NetworkPolicies, PDBs, ServiceMonitors and HPAs
// selecting by those keys match instead of silently selecting nothing.
// version is pinned to the buildinfo.Version literal (the string
// release.yml verifies; AGENTS.md release steps bump it with the tag).
// Job templates are exempt here: their pod labels are pinned by the
// orchestrator contract tests and their object labels carry a templated
// migration-id.
func TestWorkloadsDeclareRecommendedLabels(t *testing.T) {
	wantVersion := readBuildinfoVersion(t)
	required := []string{"app.kubernetes.io/name", "app.kubernetes.io/version", "app.kubernetes.io/component", "app.kubernetes.io/part-of", "app.kubernetes.io/managed-by"}
	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		if rel == "internal/orchestrator/templates/job-source.yaml" || rel == "internal/orchestrator/templates/job-dest.yaml" {
			continue
		}
		for _, obj := range decodeAll(t, path) {
			switch obj.GetKind() {
			case "Pod", "Deployment", "DaemonSet", "StatefulSet":
			default:
				continue
			}
			checked++
			where := fmt.Sprintf("%s: %s %s", rel, obj.GetKind(), obj.GetName())
			for _, key := range required {
				if obj.GetLabels()[key] == "" {
					t.Errorf("%s metadata.labels lacks %s", where, key)
				}
			}
			if got := obj.GetLabels()["app.kubernetes.io/version"]; got != "" && got != wantVersion {
				t.Errorf("%s app.kubernetes.io/version = %q, want buildinfo.Version %q", where, got, wantVersion)
			}
			var templateLabels map[string]string
			if obj.GetKind() == "Pod" {
				templateLabels = obj.GetLabels()
			} else {
				templateLabels, _, _ = unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
			}
			for _, key := range required {
				if templateLabels[key] == "" {
					t.Errorf("%s template labels lack %s", where, key)
				}
			}
			if got := templateLabels["app.kubernetes.io/version"]; got != "" && got != wantVersion {
				t.Errorf("%s template app.kubernetes.io/version = %q, want %q", where, got, wantVersion)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no workloads checked; the label check passed vacuously")
	}
}

// readBuildinfoVersion extracts the Version literal from
// internal/buildinfo/buildinfo.go without importing it.
func readBuildinfoVersion(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.RepoRoot(t), "internal", "buildinfo", "buildinfo.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "var Version = ") {
			v := strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "var Version = ")), "\"")
			if v != "" {
				return v
			}
		}
	}
	t.Fatal("buildinfo.Version literal not found")
	return ""
}

// TestLongRunningWorkloadsDeclarePreStop pins graceful-shutdown wiring
// for long-running workloads: a preStop hook, plus a
// terminationGracePeriodSeconds covering it. One-shot Jobs are exempt
// (no endpoint window); pause placeholders are exempt (no traffic).
// The application half is signalctx.Notify + httpserve.Serve /
// GracefulStop in source; this pins only the manifest half.
func TestLongRunningWorkloadsDeclarePreStop(t *testing.T) {
	checked := 0
	graceChecked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			var podSpec map[string]any
			switch obj.GetKind() {
			case "Pod":
				podSpec, _, _ = unstructured.NestedMap(obj.Object, "spec")
			case "Deployment", "DaemonSet":
				podSpec, _, _ = unstructured.NestedMap(obj.Object, "spec", "template", "spec")
			default:
				continue
			}
			if podSpec == nil {
				continue
			}
			raw, _, _ := unstructured.NestedSlice(podSpec, "containers")
			hasPreStop := false
			for i, item := range raw {
				c, ok := item.(map[string]any)
				if !ok {
					continue
				}
				name, _ := c["name"].(string)
				lc, _, _ := unstructured.NestedMap(c, "lifecycle")
				if _, ok := lc["preStop"]; ok {
					hasPreStop = true
				}
				if probeExemptContainers[rel][name] {
					continue
				}
				if image, _ := c["image"].(string); strings.HasPrefix(image, "registry.k8s.io/pause:") {
					continue
				}
				if obj.GetKind() == "Pod" && (obj.GetName() == "mig-helper" || obj.GetName() == "kata-src") {
					continue
				}
				checked++
				if _, ok := lc["preStop"]; !ok {
					t.Errorf("%s: %s %s containers[%d] (%s) lacks lifecycle.preStop; SIGTERM races endpoint removal", rel, obj.GetKind(), obj.GetName(), i, name)
				}
			}
			if hasPreStop {
				graceChecked++
				grace, foundGrace, _ := unstructured.NestedInt64(podSpec, "terminationGracePeriodSeconds")
				if !foundGrace || grace < 30 {
					t.Errorf("%s: %s %s has preStop but terminationGracePeriodSeconds=%d (want >=30 to cover drain)", rel, obj.GetKind(), obj.GetName(), grace)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no containers checked; the preStop check passed vacuously")
	}
	if graceChecked == 0 {
		t.Fatal("no preStop workloads found; the grace check passed vacuously")
	}
}

// noProbeContainers are long-running workloads with no probe surface that
// a probe could meaningfully check: the e2e pause placeholders
// (scripts/manifests/pod-{src,dest}.yaml) only hold a pod IP / netns for
// the harness; pause listens on nothing, so any tcp/exec probe would be
// fake health. Keyed by manifest like privilegedContainers.
var noProbeContainers = map[string]map[string]bool{
	"scripts/manifests/pod-src.yaml":  {"pause": true},
	"scripts/manifests/pod-dest.yaml": {"pause": true},
}

// TestLongRunningWorkloadsDeclareProbes pins the probe floor for every
// long-running workload: each container carries a liveness and a
// readiness probe, or a startup probe when it has no HTTP surface (the
// factory's unix-socket containers). One-shot Jobs are exempt: they are
// not restarted, so a liveness probe only adds noise. Pause placeholders
// are exempt (probeExemptContainers, and any container on the
// registry.k8s.io/pause image): pause pods (mig-helper, kata-src) run
// no server, so a probe can only exec a path the pause image does not
// ship. The infra image serves no HTTP surface to probe and its
// liveness is the pod's own state, so kubelet restart would only
// recreate the same pause pod. They stay on the hardening and image-pin
// floors above.
func TestLongRunningWorkloadsDeclareProbes(t *testing.T) {
	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			switch obj.GetKind() {
			case "Deployment", "DaemonSet", "Pod":
			default:
				continue
			}
			var podSpec map[string]any
			if obj.GetKind() == "Pod" {
				podSpec, _, _ = unstructured.NestedMap(obj.Object, "spec")
			} else {
				podSpec, _, _ = unstructured.NestedMap(obj.Object, "spec", "template", "spec")
			}
			if podSpec == nil {
				continue
			}
			if obj.GetKind() == "Pod" && (obj.GetName() == "mig-helper" || obj.GetName() == "kata-src") {
				continue
			}
			raw, _, _ := unstructured.NestedSlice(podSpec, "containers")
			for i, item := range raw {
				c, ok := item.(map[string]any)
				if !ok {
					continue
				}
				name, _ := c["name"].(string)
				if probeExemptContainers[rel] != nil && probeExemptContainers[rel][name] {
					continue
				}
				if image, _ := c["image"].(string); strings.HasPrefix(image, "registry.k8s.io/pause:") {
					continue
				}
				checked++
				where := fmt.Sprintf("%s: %s %s containers[%d] (%s)", rel, obj.GetKind(), obj.GetName(), i, name)
				if probeExemptContainers[rel][name] {
					continue
				}
				_, hasLive := c["livenessProbe"]
				_, hasReady := c["readinessProbe"]
				_, hasStartup := c["startupProbe"]
				if probeExemptContainers[rel][name] || noProbeContainers[rel][name] {
					continue
				}
				if !hasLive || (!hasReady && !hasStartup) {
					t.Errorf("%s: long-running container lacks liveness+readiness (or startup) probe", where)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no long-running containers checked; the probe check passed vacuously")
	}
}
