package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/clispec"
)

// TestProbeOutputPlacementParity pins the probe -o contract: `probe`
// and `-o json probe` must behave the same. Gate strips -o wherever it
// appears, so `probe -o json`, `-o json probe`, and
// `probe --listen S -o json` all reach the probe dispatch in json mode,
// while bare `probe` stays text mode. A pre-Gate intercept used to
// make `probe -o json` a raw flag error with no structured envelope
// while `-o json probe` got one.
func TestProbeOutputPlacementParity(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "nope.sock")
	for _, tc := range []struct {
		args     []string
		wantMode string
	}{
		{[]string{"probe", "-o", "json", "--listen", missing}, "json"},
		{[]string{"-o", "json", "probe", "--listen", missing}, "json"},
		{[]string{"probe", "--listen", missing, "-o", "json"}, "json"},
		{[]string{"probe", "--listen", missing}, "auto"},
	} {
		var stdout, stderr bytes.Buffer
		mode, rest, code, handled := clispec.Gate(tc.args, &stdout, &stderr, "katamaran-factory", buildinfo.Version, gateDoc(), printUsage)
		if handled || code != 0 || mode != tc.wantMode || len(rest) == 0 || rest[0] != "probe" {
			t.Fatalf("Gate: handled=%v code=%d mode=%s rest=%v", handled, code, mode, rest)
		}
		probeCode := runProbeCLI(rest[1:], &stdout, &stderr, mode != "json")
		if mode == "json" {
			clispec.Finish(&stderr, mode, probeCode)
		}
		if probeCode != 1 || stdout.Len() != 0 {
			t.Fatalf("probe: code=%d stdout=%q stderr=%q, want silent-stdout exit 1", probeCode, stdout.String(), stderr.String())
		}
		if mode == "json" {
			if !strings.HasSuffix(strings.TrimSuffix(stderr.String(), "\n"), "{\"error\":{\"kind\":\"failure\",\"message\":\"command failed\"}}") {
				t.Fatalf("probe json: stderr=%q, want failure envelope last", stderr.String())
			}
		} else if !strings.Contains(stderr.String(), "Error: factory probe failed") {
			t.Fatalf("probe text: stderr=%q, want human-readable failure", stderr.String())
		}
	}
	for _, tc := range []struct {
		args []string
		mode string
	}{
		{[]string{"probe", "-o", "json", "--bogus"}, "json"},
		{[]string{"-o", "json", "probe", "--bogus"}, "json"},
		{[]string{"probe", "--bogus"}, "auto"},
	} {
		var stdout, stderr bytes.Buffer
		mode, rest, _, handled := clispec.Gate(tc.args, &stdout, &stderr, "katamaran-factory", buildinfo.Version, gateDoc(), printUsage)
		if handled || mode != tc.mode {
			t.Fatalf("Gate usage: handled=%v mode=%s", handled, mode)
		}
		ucode := runProbeCLI(rest[1:], &stdout, &stderr, mode != "json")
		if mode == "json" {
			clispec.Finish(&stderr, mode, ucode)
		}
		if ucode != 2 || stdout.Len() != 0 {
			t.Fatalf("probe usage: code=%d stdout=%q stderr=%q, want exit 2", ucode, stdout.String(), stderr.String())
		}
		if mode == "json" && !strings.HasSuffix(strings.TrimSuffix(stderr.String(), "\n"), "{\"error\":{\"kind\":\"usage\",\"message\":\"invalid arguments\"}}") {
			t.Fatalf("probe usage json: stderr=%q, want usage envelope last", stderr.String())
		}
		if mode != "json" && strings.Contains(stderr.String(), "\"kind\":") {
			t.Fatalf("probe usage text: stderr=%q, want no envelope", stderr.String())
		}
	}
	for _, args := range [][]string{{"probe", "-o", "bogus"}, {"-o", "bogus", "probe"}} {
		var stdout, stderr bytes.Buffer
		_, _, code, handled := clispec.Gate(args, &stdout, &stderr, "katamaran-factory", buildinfo.Version, gateDoc(), printUsage)
		if !handled || code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "Error: --output requires auto, text, or json") {
			t.Fatalf("Gate bad -o: handled=%v code=%d stdout=%q stderr=%q", handled, code, stdout.String(), stderr.String())
		}
	}
}
