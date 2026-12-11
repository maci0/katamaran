package orchestrator

import (
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/maci0/katamaran/internal/migcontract"
)

// TestDowntimeCRDDefaultMatchesCLI pins the CRD's downtimeMS default to
// migcontract.DefaultDowntimeMS. The schema used to default 0, so every
// Migration CR that omitted the field silently skipped the --downtime arg
// while the katamaran CLI defaulted 25 — QEMU then ran with no downtime
// bound. Mirrors TestMultifdCRDDefaultMatchesCLI.
func TestDowntimeCRDDefaultMatchesCLI(t *testing.T) {
	t.Parallel()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	var crdPath string
	for {
		candidate := filepath.Join(dir, "config", "crd", "migration.yaml")
		if _, statErr := os.Stat(candidate); statErr == nil {
			crdPath = candidate
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find config/crd/migration.yaml above the working directory")
		}
		dir = parent
	}
	data, err := os.ReadFile(crdPath)
	if err != nil {
		t.Fatalf("read %s: %v", crdPath, err)
	}
	obj := map[string]any{}
	if err := k8syaml.Unmarshal(data, &obj); err != nil {
		t.Fatalf("decode %s: %v", crdPath, err)
	}
	versions, _, _ := unstructured.NestedSlice(obj, "spec", "versions")
	var got int64 = -1
	for _, v := range versions {
		value, found, err := unstructured.NestedInt64(v.(map[string]any),
			"schema", "openAPIV3Schema", "properties", "spec", "properties", "downtimeMS", "default")
		if err != nil {
			t.Fatalf("read spec.downtimeMS default: %v", err)
		}
		if found {
			got = value
			break
		}
	}
	if want := int64(migcontract.DefaultDowntimeMS); got != want {
		t.Errorf("CRD downtimeMS default = %d, want %d (migcontract.DefaultDowntimeMS)", got, want)
	}
}
