package manifests

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
)

// Inline manifests in shell heredocs (deploy/migrate.sh's cmdline
// stager Pod, scripts/minikube-test.sh's kata-test Pod,
// scripts/e2e.sh's Migration CR) are applied straight from the script
// text, so they never pass through manifestFiles: the hardening,
// image-pin and cross-reference tests above cannot see them, and a
// heredoc Pod could silently lose its seccomp floor or gain a
// floating image tag. This test extracts every heredoc body that
// carries a `kind:` line, substitutes ${VAR} placeholders the way
// the shell would (with a benign token), and holds the result to
// the same floors: typed Pod decode, container hardening,
// digest pinning for literal images, volume/mount and
// namespace integrity. The Migration heredoc is checked against
// the CRD schema instead, since no Go type decodes it.
func TestHeredocManifestsMeetHardeningFloor(t *testing.T) {
	scripts := []string{
		filepath.Join("deploy", "migrate.sh"),
		filepath.Join("scripts", "minikube-test.sh"),
		filepath.Join("scripts", "e2e.sh"),
	}
	root := testutil.RepoRoot(t)
	heredocRe := regexp.MustCompile(`<<-?\s*'?([A-Za-z_][A-Za-z0-9_]*)'?`)
	substRe := regexp.MustCompile(`\$(\{[A-Za-z_][A-Za-z0-9_]*\}|\{[A-Za-z_][A-Za-z0-9_]*[^}]*\}|[A-Za-z_][A-Za-z0-9_]*)`)

	crdSpecProps, crdSpecRequired := migrationCRDSchema(t)

	seen := map[string]bool{}
	for _, rel := range scripts {
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		lines := strings.Split(string(raw), "\n")
		for i := 0; i < len(lines); i++ {
			m := heredocRe.FindStringSubmatch(lines[i])
			if m == nil {
				continue
			}
			delim := m[1]
			var body []string
			j := i + 1
			for ; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) == delim {
					break
				}
				body = append(body, lines[j])
			}
			i = j
			text := strings.Join(body, "\n")
			if !strings.Contains(text, "\nkind:") && !strings.HasPrefix(text, "kind:") {
				continue
			}
			// Shell substitution: ${VAR}, ${VAR:-def} and $VAR all
			// become one benign token; a value that must survive
			// as a path or name stays a plain scalar.
			rendered := substRe.ReplaceAllStringFunc(text, func(m string) string {
				inner := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(m, "${"), "$"), "}")
				return "placeholder-" + inner
			})
			docs := splitYAMLDocs(t, rendered)
			if len(docs) == 0 {
				t.Errorf("%s heredoc at line %d: kind-bearing body rendered no documents", rel, i+1)
				continue
			}
			for _, doc := range docs {
				kind := doc.GetKind()
				name := doc.GetName()
				ns := doc.GetNamespace()
				seen[rel+" "+kind+"/"+name] = true
				if ns == "" {
					t.Errorf("%s heredoc %s/%s: metadata.namespace unset; the apply relies on the caller's -n context, so the same script lands the object in different namespaces", rel, kind, name)
				}
				switch kind {
				case "Pod":
					checkHeredocPod(t, rel, name, doc)
				case "Migration":
					checkHeredocMigration(t, rel, name, doc, crdSpecProps, crdSpecRequired)
				default:
					t.Errorf("%s heredoc: unrecognised inline kind %q (object %s); extend this test or move the manifest to a .yaml file the suite already covers", rel, kind, name)
				}
			}
		}
	}
	// Non-vacuous: the three known inline objects must be found, so a
	// heredoc rewrite that renames a marker fails here instead of
	// silently dropping coverage.
	for _, want := range []string{
		"deploy/migrate.sh Pod/placeholder-",
		"scripts/minikube-test.sh Pod/kata-test",
		"scripts/e2e.sh Migration/placeholder",
	} {
		// The stager name shell-expands to
		// katamaran-cmdline-stager-<migration-id>; after
		// substitution the suffix is a single token.
		found := false
		for k := range seen {
			if strings.HasPrefix(k, want) || k == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("inline manifest %q not found in heredocs (saw %v); coverage passed vacuously", want, seen)
		}
	}
}

func splitYAMLDocs(t *testing.T, text string) []*unstructured.Unstructured {
	t.Helper()
	var out []*unstructured.Unstructured
	reader := k8syaml.NewYAMLReader(bufio.NewReader(bytes.NewReader([]byte(text))))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("heredoc body: split: %v\n---\n%s", err, text)
		}
		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}
		obj := &unstructured.Unstructured{}
		if err := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(doc), 4096).Decode(obj); err != nil {
			t.Fatalf("heredoc body does not parse as YAML after substitution: %v\n---\n%s", err, text)
		}
		if obj.GetKind() == "" {
			continue
		}
		out = append(out, obj)
	}
}

func checkHeredocPod(t *testing.T, rel, name string, obj *unstructured.Unstructured) {
	t.Helper()
	// Same recommended-label floor as file manifests
	// (TestWorkloadsDeclareRecommendedLabels): an inline pod a selector
	// targets by these keys must not drop them silently.
	for _, key := range []string{"app.kubernetes.io/name", "app.kubernetes.io/version", "app.kubernetes.io/component", "app.kubernetes.io/part-of", "app.kubernetes.io/managed-by"} {
		if obj.GetLabels()[key] == "" {
			t.Errorf("%s heredoc Pod %s metadata.labels lacks %s", rel, name, key)
		}
	}
	spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
	podSCPresent := false
	if _, found, _ := unstructured.NestedMap(spec, "securityContext", "seccompProfile"); found {
		podSCPresent = true
	}
	podNonRoot := false
	if v, found, _ := unstructured.NestedBool(spec, "securityContext", "runAsNonRoot"); found && v {
		podNonRoot = true
	}
	if v, found, _ := unstructured.NestedBool(spec, "automountServiceAccountToken"); !found || v {
		t.Errorf("%s heredoc Pod %s: automountServiceAccountToken is not false; these one-shot pods never call the apiserver as themselves", rel, name)
	}
	volumes := map[string]bool{}
	if vols, _, _ := unstructured.NestedSlice(spec, "volumes"); vols != nil {
		for _, v := range vols {
			if vm, ok := v.(map[string]any); ok {
				n, _ := vm["name"].(string)
				volumes[n] = true
			}
		}
	}
	for _, field := range []string{"containers", "initContainers"} {
		cs, _, _ := unstructured.NestedSlice(spec, field)
		for _, cv := range cs {
			c, _ := cv.(map[string]any)
			cname, _ := c["name"].(string)
			sc, _, _ := unstructured.NestedMap(c, "securityContext")
			priv, _, _ := unstructured.NestedBool(sc, "privileged")
			if !priv {
				// kata-test's nginx master binds :80 as root (mirrors
				// demo/nginx-kata.yaml, runAsRootContainers): runAsNonRoot
				// deliberately unset there, exempt here by pod name.
				if v, found, _ := unstructured.NestedBool(sc, "runAsNonRoot"); name != "kata-test" && (!found || !v) && !podNonRoot {
					t.Errorf("%s heredoc Pod %s container %q: runAsNonRoot not true at pod or container level", rel, name, cname)
				}
				// kata-test mirrors demo/nginx-kata.yaml: nginx writes its pid
				// and temp bodies under /var/cache/nginx, so root stays writable.
				if v, found, _ := unstructured.NestedBool(sc, "readOnlyRootFilesystem"); name != "kata-test" && (!found || !v) {
					t.Errorf("%s heredoc Pod %s container %q: readOnlyRootFilesystem not true; writable paths belong on volumes", rel, name, cname)
				}
				if v, found, _ := unstructured.NestedBool(sc, "allowPrivilegeEscalation"); !found {
					t.Errorf("%s heredoc Pod %s container %q: no allowPrivilegeEscalation; every other pod in the tree pins it", rel, name, cname)
				} else if v {
					t.Errorf("%s heredoc Pod %s container %q: allowPrivilegeEscalation is true", rel, name, cname)
				}
				dropsAll := false
				if drops, found, _ := unstructured.NestedSlice(sc, "capabilities", "drop"); found {
					for _, d := range drops {
						if ds, _ := d.(string); ds == "ALL" {
							dropsAll = true
						}
					}
				}
				if !dropsAll {
					t.Errorf("%s heredoc Pod %s container %q: capabilities.drop does not include ALL", rel, name, cname)
				}
				// capabilities.add needs a documented reason, same floor as
				// file manifests: kata-test's nginx caps mirror
				// demo/nginx-kata.yaml (bind :80, drop to worker uid).
				if adds, found, _ := unstructured.NestedSlice(sc, "capabilities", "add"); found && len(adds) > 0 {
					allowed := map[string]bool{}
					if name == "kata-test" && cname == "nginx" {
						for _, a := range []string{"CHOWN", "NET_BIND_SERVICE", "SETGID", "SETUID"} {
							allowed[a] = true
						}
					}
					for _, a := range adds {
						if s, _ := a.(string); !allowed[s] {
							t.Errorf("%s heredoc Pod %s container %q: capabilities.add %q has no documented allowlist entry", rel, name, cname, s)
						}
					}
				}
			}
			_, ctrSeccomp := sc["seccompProfile"]
			if !podSCPresent && !ctrSeccomp {
				t.Errorf("%s heredoc Pod %s container %q: no seccompProfile at pod or container level", rel, name, cname)
			}
			res, _, _ := unstructured.NestedMap(c, "resources")
			if res == nil {
				t.Errorf("%s heredoc Pod %s container %q: no resources", rel, name, cname)
			} else {
				if _, ok := res["requests"]; !ok {
					t.Errorf("%s heredoc Pod %s container %q: no resources.requests", rel, name, cname)
				}
				if _, ok := res["limits"]; !ok {
					t.Errorf("%s heredoc Pod %s container %q: no resources.limits", rel, name, cname)
				}
			}
			if img, _ := c["image"].(string); img != "" && !strings.Contains(img, "${") && !strings.HasPrefix(img, "placeholder-") {
				if !strings.Contains(img, "@sha256:") {
					t.Errorf("%s heredoc Pod %s container %q: literal image %q is not digest-pinned", rel, name, cname, img)
				}
			}
			if mounts, _, _ := unstructured.NestedSlice(c, "volumeMounts"); mounts != nil {
				for _, mv := range mounts {
					if mm, ok := mv.(map[string]any); ok {
						mn, _ := mm["name"].(string)
						if !volumes[mn] {
							t.Errorf("%s heredoc Pod %s container %q: volumeMount %q has no matching volume", rel, name, cname, mn)
						}
					}
				}
			}
		}
	}
}

func checkHeredocMigration(t *testing.T, rel, name string, obj *unstructured.Unstructured, props, required map[string]bool) {
	t.Helper()
	spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
	for k := range spec {
		if !props[k] {
			t.Errorf("%s heredoc Migration %s: spec.%s is not in the CRD schema; the apiserver would prune it silently", rel, name, k)
		}
	}
	for k := range required {
		if _, ok := spec[k]; !ok {
			t.Errorf("%s heredoc Migration %s: required spec.%s absent; apply would be rejected", rel, name, k)
		}
	}
	spNS, _, _ := unstructured.NestedString(spec, "sourcePod", "namespace")
	if spNS != obj.GetNamespace() {
		t.Errorf("%s heredoc Migration %s: spec.sourcePod.namespace %q differs from metadata.namespace %q; the controller rejects cross-namespace source pods", rel, name, spNS, obj.GetNamespace())
	}
}

func migrationCRDSchema(t *testing.T) (props, required map[string]bool) {
	t.Helper()
	docs := decodeAll(t, filepath.Join(testutil.RepoRoot(t), "config", "crd", "migration.yaml"))
	if len(docs) == 0 {
		t.Fatal("CRD decoded no documents")
	}
	versions, _, _ := unstructured.NestedSlice(docs[0].Object, "spec", "versions")
	if len(versions) == 0 {
		t.Fatal("CRD has no versions")
	}
	v0, ok := versions[0].(map[string]any)
	if !ok {
		t.Fatal("CRD versions[0] is not a map")
	}
	schemaProps, _, _ := unstructured.NestedMap(v0, "schema", "openAPIV3Schema", "properties", "spec", "properties")
	if schemaProps == nil {
		t.Fatal("CRD spec schema has no properties")
	}
	props = map[string]bool{}
	for k := range schemaProps {
		props[k] = true
	}
	required = map[string]bool{}
	if reqList, found, _ := unstructured.NestedSlice(v0, "schema", "openAPIV3Schema", "properties", "spec", "required"); found {
		for _, r := range reqList {
			if s, ok := r.(string); ok {
				required[s] = true
			}
		}
	}
	return props, required
}
