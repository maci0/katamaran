package factory

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// cachepbManifests are the provenance manifest itself, not vendored code,
// so they carry no digest of their own (mirrors dashboard assets).
const (
	cachepbChecksumsFile = "SHA256SUMS"
	cachepbProvenanceDoc = "ATTRIBUTION.md"
)

// TestVendoredCachepbMatchSHA256SUMS pins the vendored Apache-2.0 CacheService
// bindings to the digests recorded in cachepb/SHA256SUMS. A regenerated or
// edited binding changes its digest and fails here instead of shipping
// unreviewed, the same rule TestVendoredAssetsMatchSHA256SUMS enforces for
// the dashboard bundles. The upstream commit is not recorded (the proto
// carries no version field); the digest, not a tag name, is the pin.
func TestVendoredCachepbMatchSHA256SUMS(t *testing.T) {
	dir := cachepbDir(t)
	want, err := readCachepbChecksums(filepath.Join(dir, cachepbChecksumsFile))
	if err != nil {
		t.Fatalf("read %s: %v", cachepbChecksumsFile, err)
	}
	if len(want) == 0 {
		t.Fatalf("%s lists no vendored files", cachepbChecksumsFile)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read cachepb dir: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == cachepbChecksumsFile || name == cachepbProvenanceDoc || name == "LICENSE-APACHE-2.0" {
			continue
		}
		digest, ok := want[name]
		if !ok {
			t.Errorf("%s: vendored file has no digest in %s; record one with sha256sum before shipping it", name, cachepbChecksumsFile)
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		sum := sha256.Sum256(body)
		if got := hex.EncodeToString(sum[:]); got != digest {
			t.Errorf("%s: digest %s does not match %s", name, got, cachepbChecksumsFile)
		}
	}
	for name := range want {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s: listed in %s but missing on disk", name, cachepbChecksumsFile)
		}
	}
	// The attribution must name the upstream source and license so a
	// downstream redistributor can trace the grant back to its origin.
	attr, err := os.ReadFile(filepath.Join(dir, cachepbProvenanceDoc))
	if err != nil {
		t.Fatalf("read %s: %v", cachepbProvenanceDoc, err)
	}
	for _, want := range []string{"kata-containers", "Apache-2.0", "cache.proto"} {
		if !bytes.Contains(attr, []byte(want)) {
			t.Errorf("%s: provenance record must name %q", cachepbProvenanceDoc, want)
		}
	}
}

func cachepbDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	// This test lives in internal/factory; the vendored package is the
	// cachepb subdirectory of the same package directory.
	return filepath.Join(filepath.Dir(file), "cachepb")
}

func readCachepbChecksums(path string) (map[string]string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sums := make(map[string]string)
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return nil, fmt.Errorf("malformed line: %q", line)
		}
		if _, dup := sums[fields[1]]; dup {
			return nil, fmt.Errorf("duplicate entry for %q", fields[1])
		}
		sums[fields[1]] = fields[0]
	}
	return sums, nil
}
