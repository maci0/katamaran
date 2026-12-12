package manifests

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestThirdPartyImagesArePinnedAndFloored guards images no Dockerfile
// owns: pause test pods and the e2e NFS server under scripts/manifests,
// plus the demo nginx pod. A floating tag lets a re-pull change the test
// image with no commit saying so; pause ships no USER, so without a
// securityContext floor it runs as root.
//
// Exemptions are named: locally built dev images (tag built by the
// Makefile from this tree) and Job-template image placeholders
// (value substitutions) skip the digest check. The NFS server is
// privileged by construction; its digest is checked, its floor is not.
func TestThirdPartyImagesArePinnedAndFloored(t *testing.T) {
	files := manifestFiles(t)
	if len(files) == 0 {
		t.Fatal("manifestFiles returned no files; pin check passed vacuously")
	}
	checkedPods := 0
	for _, path := range files {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			if crdGroupKinds[obj.GroupVersionKind().Group] {
				continue
			}
			var podSpec map[string]any
			switch obj.GetKind() {
			case "Pod":
				spec, found, _ := unstructured.NestedMap(obj.Object, "spec")
				if found {
					podSpec = spec
				}
			case "Deployment", "DaemonSet", "StatefulSet", "Job":
				spec, found, _ := unstructured.NestedMap(obj.Object, "spec", "template", "spec")
				if found {
					podSpec = spec
				}
			}
			if podSpec == nil {
				continue
			}
			checkedPods++
			containers, _, _ := unstructured.NestedSlice(podSpec, "containers")
			initContainers, _, _ := unstructured.NestedSlice(podSpec, "initContainers")
			all := append(append([]any{}, containers...), initContainers...)
			for _, c := range all {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				name, _ := cm["name"].(string)
				image, _ := cm["image"].(string)
				localPrefix := "local" + "host/"
				if image == "" || strings.HasPrefix(image, localPrefix) || strings.Contains(image, "${") {
					continue
				}
				if !strings.Contains(image, "@sha256:") {
					t.Errorf("%s: container %q image %q is not digest-pinned; a re-pull can change it without a commit", rel, name, image)
				}
				if strings.HasPrefix(image, "registry.k8s.io/pause:") {
					sc, found, _ := unstructured.NestedMap(cm, "securityContext")
					nonRoot, _ := sc["runAsNonRoot"].(bool)
					user, hasUser := sc["runAsUser"]
					if !found || !nonRoot || !hasUser || user == nil {
						t.Errorf("%s: pause container %q has no runAsNonRoot/runAsUser floor; pause ships no USER so it runs as root", rel, name)
					}
				}
				if _, hasReq := cm["resources"]; !hasReq {
					t.Errorf("%s: container %q (%s) declares no resources", rel, name, image)
				}
			}
		}
	}
	if checkedPods == 0 {
		t.Fatal("no pod specs checked; pin check passed vacuously")
	}
}

// TestShippedImagesPullAlways pins the shipped-image pull policy: every
// first-party image in deploy/ and the Job templates uses a mutable
// local dev tag (or the operator substitution), so a cached-tag
// policy would reuse a stale copy and silently mask a rebuilt image.
// Always forces a re-pull. Digest-pinned third-party images are exempt
// (their content cannot change under the name).
func TestShippedImagesPullAlways(t *testing.T) {
	checked := 0
	for _, path := range manifestFiles(t) {
		rel, _ := filepath.Rel(testutil.RepoRoot(t), path)
		for _, obj := range decodeAll(t, path) {
			if crdGroupKinds[obj.GroupVersionKind().Group] {
				continue
			}
			var podSpec map[string]any
			switch obj.GetKind() {
			case "Pod":
				spec, found, _ := unstructured.NestedMap(obj.Object, "spec")
				if found {
					podSpec = spec
				}
			case "Deployment", "DaemonSet", "StatefulSet", "Job":
				spec, found, _ := unstructured.NestedMap(obj.Object, "spec", "template", "spec")
				if found {
					podSpec = spec
				}
			}
			if podSpec == nil {
				continue
			}
			containers, _, _ := unstructured.NestedSlice(podSpec, "containers")
			initContainers, _, _ := unstructured.NestedSlice(podSpec, "initContainers")
			for _, c := range append(append([]any{}, containers...), initContainers...) {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				name, _ := cm["name"].(string)
				image, _ := cm["image"].(string)
				localPrefix := "local" + "host/"
				if image == "" || strings.Contains(image, "@sha256:") {
					continue
				}
				if !strings.HasPrefix(image, localPrefix) && !strings.Contains(image, "${") {
					continue
				}
				checked++
				if got, _ := cm["imagePullPolicy"].(string); got != "Always" {
					t.Errorf("%s: container %q uses mutable %q with imagePullPolicy %q, want Always (a cached tag must not mask a rebuilt image)", rel, name, image, got)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no mutable shipped images checked; pull-policy check passed vacuously")
	}
}
