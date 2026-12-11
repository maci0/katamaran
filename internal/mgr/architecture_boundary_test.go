package mgr

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMgrDoesNotImportController pins the dependency direction between
// the mgr transport package and the reconciler: internal/mgr must stay
// off internal/controller in non-test code. The webhook surface reaches
// the reconciler through AdmissionDecider and the /metrics progress
// series through ProgressSnapshot, both wired in cmd/katamaran-mgr, so
// a direct import here is a layering regression, not a shortcut.
func TestMgrDoesNotImportController(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range file.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "github.com/maci0/katamaran/internal/controller" {
				t.Fatalf("%s imports internal/controller; use AdmissionDecider/ProgressSnapshot (wired in cmd/katamaran-mgr)", name)
			}
		}
	}
}
