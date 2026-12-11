package migration

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/migcontract"
)

// FuzzRecordSandboxMatches drives arbitrary /proc cmdline bytes through
// the sandbox-PID scan: raw cmdline content of every process on the node
// is untrusted, and the scan's index arithmetic (anchor offsets, token
// lengths, prefix probes) must never panic or record a sandbox it did
// not literally match. Oracle: an independent brute-force check that for
// every wanted uuid, best != 0 iff the raw bytes contain the literal
// needle "sandbox-"+uuid followed by a non-identifier byte or
// end-of-buffer (the production scan's contract), and that a
// two-process scan keeps the lowest PID and reports a uuid matched by
// both processes once in multi. Same-process duplicate anchors count
// once (gen dedup).
func FuzzRecordSandboxMatches(f *testing.F) {
	// uuids travel as one comma-joined string: Go fuzz arguments cannot
	// be slices other than []byte. Empty string means no uuids.
	seeds := []struct {
		raw   []byte
		uuids string
	}{
		{[]byte("qemu\x00-sandbox\x00sandbox-abc123\x00"), "abc123"},
		{[]byte("sandbox-"), "abc"},
		{[]byte("sandbox-abc"), "abc,ab"},
		{[]byte("sandbox-abc/sandbox-abd\x00"), "abc,abd,ab"},
		{[]byte(""), "abc"},
		{[]byte("sandbox-.."), "..,."},
		{[]byte("sandbox-abc\x00sandbox-abc"), "abc"},
		{nil, ""},
		{[]byte("xsandbox-abc"), "abc"},
	}
	for _, s := range seeds {
		f.Add(s.raw, s.uuids)
	}

	f.Fuzz(func(t *testing.T, raw []byte, uuidsCSV string) {
		var uuids []string
		if uuidsCSV != "" {
			uuids = strings.Split(uuidsCSV, ",")
		}
		wanted := newProcWantSet(uuids)
		if wanted == nil {
			return
		}
		accepted := make(map[string]bool, len(wanted.byName))
		for uuid := range wanted.byName {
			accepted[uuid] = true
		}
		// Production contract (recordSandboxMatches doc): a wanted uuid
		// matches iff the identifier token right after a "sandbox-"
		// anchor starts with it. Prefix match, no boundary required:
		// wanted {"abc","ab"} both match token "abc".
		matches := func(uuid string) bool {
			needle := append([]byte("sandbox-"), uuid...)
			return bytes.Contains(raw, needle)
		}

		var multi []string
		recordSandboxMatches(raw, wanted, 4242, 1, &multi) // must not panic
		for uuid, w := range wanted.byName {
			if matches(uuid) && w.best != 4242 {
				t.Fatalf("uuid %q present in raw %q: best=%d, want 4242", uuid, raw, w.best)
			}
			if !matches(uuid) && w.best != 0 {
				t.Fatalf("uuid %q absent from raw %q: best=%d, want 0", uuid, raw, w.best)
			}
		}
		for _, uuid := range uuids {
			if !accepted[uuid] {
				continue
			}
			if got := wanted.byName[uuid].best != 0; got != matches(uuid) {
				t.Fatalf("uuid %q: recorded=%v, oracle=%v (raw %q)", uuid, got, matches(uuid), raw)
			}
		}
		if len(multi) != 0 {
			t.Fatalf("single-process scan reported multi=%v", multi)
		}

		// Second process, lower PID: a uuid matched by both keeps the
		// lower PID and is reported in multi exactly once.
		var multi2 []string
		recordSandboxMatches(raw, wanted, 7, 2, &multi2)
		reported := make(map[string]int, len(multi2))
		for _, uuid := range multi2 {
			reported[uuid]++
		}
		for uuid, w := range wanted.byName {
			wantMulti := 0
			if matches(uuid) {
				wantMulti = 1
				if w.best != 7 {
					t.Fatalf("uuid %q matched by both processes: best=%d, want lowest pid 7", uuid, w.best)
				}
			} else if w.best != 0 {
				t.Fatalf("uuid %q unmatched but best=%d", uuid, w.best)
			}
			if reported[uuid] != wantMulti {
				t.Fatalf("uuid %q: multi reported %d times, want %d (multi2=%v)", uuid, reported[uuid], wantMulti, multi2)
			}
		}
	})
}

// FuzzScanPodLogMarkers drives arbitrary pod-log bytes through the
// apiserver log scanner that harvests KATAMARAN_*_B64 markers: the log
// stream is untrusted pod output (a compromised or buggy source pod
// controls it), and a scanner bug here would panic the dest binary or
// harvest a marker value that was never on the wire. Oracle: an
// independent line scan: for each requested marker, the first line
// containing it yields TrimSpace(rest-of-line) as the value, later lines
// never overwrite it. Uses a one-shot httptest server (no followed
// stream), so the primary-marker early return cannot truncate the scan.
func FuzzScanPodLogMarkers(f *testing.F) {
	seeds := [][]byte{
		[]byte("noise\nKATAMARAN_CMDLINE_B64=abc\nKATAMARAN_VMCONFIG_B64=vm\n"),
		[]byte("KATAMARAN_CMDLINE_B64=first\nKATAMARAN_CMDLINE_B64=second\n"),
		[]byte("prefix KATAMARAN_VMCONFIG_B64=vm suffix\n"),
		[]byte("KATAMARAN_CMDLINE_B64=\n"),
		[]byte("no markers here\n"),
		{},
		[]byte("KATAMARAN_CMDLINE_B64=no-newline-at-eof"),
		[]byte("\x00\xffKATAMARAN_AGENTCONFIG_B64=ag\x00ent\n"),
		[]byte(strings.Repeat("x", 5000) + "\nKATAMARAN_CMDLINE_B64=late\n"),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(data)
		}))
		defer srv.Close()

		// Marker order matters: with CmdlineB64Marker first the scanner
		// returns early once it arrives (followed-stream optimization,
		// pinned by TestScanPodLogMarkersReturnsPromptlyOnHeldOpenStream),
		// truncating bytesScanned. Put the opportunistic markers first
		// to fuzz the full-scan one-shot path (fetchVMConfigFromPodLog).
		markers := []string{migcontract.VMConfigB64Marker, migcontract.AgentConfigB64Marker, migcontract.CmdlineB64Marker}
		found, scanned, err := scanPodLogMarkers(context.Background(), srv.Client(), srv.URL, "token", markers...)

		if err != nil {
			if !strings.Contains(err.Error(), "exceeds") && !strings.Contains(err.Error(), "exceeded") {
				t.Fatalf("scanPodLogMarkers: %v (body %d bytes)", err, len(data))
			}
			return
		}
		if int64(len(data)) <= maxPodLogScanBytes && scanned != int64(len(data)) {
			t.Fatalf("scanned=%d, want %d (body len)", scanned, len(data))
		}

		// Independent oracle: first occurrence per marker wins.
		want := make(map[string]string)
		for _, line := range strings.Split(string(data), "\n") {
			for _, m := range markers {
				if _, done := want[m]; done {
					continue
				}
				if i := strings.Index(line, m); i >= 0 {
					want[m] = strings.TrimSpace(line[i+len(m):])
				}
			}
		}
		for _, m := range markers {
			got, ok := found[m]
			if wantVal, wantOK := want[m]; wantOK {
				if !ok {
					t.Fatalf("marker %q present in body but not harvested: %q", m, data)
				}
				if got != wantVal {
					t.Fatalf("marker %q = %q, want %q (first occurrence wins)", m, got, wantVal)
				}
			} else if ok {
				t.Fatalf("marker %q harvested as %q but absent from body: %q", m, got, data)
			}
		}
	})
}
