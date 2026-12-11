package images

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

var (
	golangTagRe = regexp.MustCompile(`golang:(\d+)\.(\d+)(?:\.(\d+))?`)
	goModRe     = regexp.MustCompile(`(?m)^go (\d+)\.(\d+)(?:\.(\d+))?`)
)

func atoiOr0(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// TestBuilderGoNotOlderThanGoMod pins the one drift that breaks builds:
// the Docker builder (GOTOOLCHAIN=local) must be at least go.mod's go
// directive, or go build refuses the module. The builder may run ahead
// (patched stdlib ahead of the directive is the documented release
// pattern, see CHANGELOG), but never behind.
func TestBuilderGoNotOlderThanGoMod(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	m := goModRe.FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatal("go.mod has no go directive")
	}
	gMaj, gMin, gPatch := atoiOr0(m[1]), atoiOr0(m[2]), atoiOr0(m[3])
	for name := range dockerfiles {
		bm := golangTagRe.FindStringSubmatch(readDockerfile(t, name))
		if bm == nil {
			t.Errorf("%s: no golang builder tag", name)
			continue
		}
		bMaj, bMin, bPatch := atoiOr0(bm[1]), atoiOr0(bm[2]), atoiOr0(bm[3])
		if bMaj < gMaj || (bMaj == gMaj && (bMin < gMin || (bMin == gMin && bPatch < gPatch))) {
			t.Errorf("%s: builder go %d.%d.%d is older than go.mod go %d.%d.%d; "+
				"GOTOOLCHAIN=local image build would refuse the module",
				name, bMaj, bMin, bPatch, gMaj, gMin, gPatch)
		}
	}
}
