package orchestrator

import (
	"math"
	"strconv"
	"strings"
	"testing"
)

// FuzzParseProgressFields hammers the KATAMARAN_* marker payload parser.
// The payload is scraped from the source pod's log stream, so a pod (or
// anyone who can write to its stdout) controls these bytes; the parsed
// integers are persisted to Migration CR status and fed into progress
// math downstream. The harness asserts the field map is a faithful
// key=value transcription and, through parseResultFields/parseInt64,
// that no accepted value is a clamped overflow.
func FuzzParseProgressFields(f *testing.F) {
	seeds := []string{
		"",
		" ",
		"status=completed ram_transferred=100 ram_total=200 ram_remaining=0",
		"downtime_ms=18 total_time_ms=1234 ram_transferred=900 ram_total=2000",
		"applied_ms=25 rtt_ms=0 auto=true",
		"  multiple   spaces=ok ",
		"message=value=with=equals status=running",
		"=novalue-at-all",
		"key=",
		"key",
		"=",
		"a=b=c=d",
		"ram_transferred=99999999999999999999 ram_total=200",
		"downtime_ms=9223372036854775807",
		"downtime_ms=9223372036854775808",
		"downtime_ms=-9223372036854775808",
		"downtime_ms=-9223372036854775809",
		"dup=1 dup=2",
		"a\x00b=1 c=d\x00",
		"\tstatus=running\nram_total=5",
		strings.Repeat("k=v ", 200),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		got := parseProgressFields(s)

		// Every emitted entry must be an exact key=value token from the
		// input: no key or value may be invented or altered.
		for k, v := range got {
			if k == "" {
				t.Fatalf("empty key emitted for %q", s)
			}
			if !strings.Contains(s, k+"="+v) {
				t.Fatalf("entry %q=%q is not a verbatim token in %q", k, v, s)
			}
		}
		// Every well-formed token must survive the round trip unless a
		// later duplicate overwrote it. Rebuild the expected last-wins
		// map independently and require exact equality.
		want := make(map[string]string, 8)
		for _, kv := range strings.Fields(s) {
			eq := strings.IndexByte(kv, '=')
			if eq <= 0 {
				continue
			}
			want[kv[:eq]] = kv[eq+1:]
		}
		if len(got) != len(want) {
			t.Fatalf("parseProgressFields(%q) = %v, want %v", s, got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("parseProgressFields(%q)[%q] = %q, want %q", s, k, got[k], v)
			}
		}

		// Marker counters: a value the fuzzer shows parses successfully in
		// range must round-trip exactly; anything else must decode to 0,
		// never the MaxInt64/MinInt64 clamp strconv returns with its error.
		downtime, transferred, total := parseResultFields(got)
		for field, v := range map[string]int64{
			"downtime_ms":     downtime,
			"ram_transferred": transferred,
			"ram_total":       total,
		} {
			raw := want[field]
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				if v != 0 {
					t.Fatalf("%s=%q: parseResultFields = %d, want 0 for unparseable/out-of-range", field, raw, v)
				}
				continue
			}
			if v != n {
				t.Fatalf("%s=%q: parseResultFields = %d, want %d", field, raw, v, n)
			}
		}
	})
}

// FuzzParseInt64 pins the no-clamp contract directly: any string strconv
// rejects (malformed or out of range) must yield 0, and any accepted
// string must round-trip. This is the guard TestParseInt64_Rejects...
// covers with examples; the fuzzer covers the surrounding space.
func FuzzParseInt64(f *testing.F) {
	for _, s := range []string{
		"", "0", "-0", "42", "-7", "+42", "007", "abc", "12abc", " 12", "12 ",
		"9223372036854775807", "9223372036854775808",
		"-9223372036854775808", "-9223372036854775809",
		"99999999999999999999", "0x10", "1_000",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		got := parseInt64(s)
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			if got != 0 {
				t.Fatalf("parseInt64(%q) = %d, want 0 (strconv error: %v)", s, got, err)
			}
			return
		}
		if got != n {
			t.Fatalf("parseInt64(%q) = %d, want %d", s, got, n)
		}
		if got == math.MaxInt64 && s != "9223372036854775807" {
			t.Fatalf("parseInt64(%q) leaked MaxInt64 clamp", s)
		}
		if got == math.MinInt64 && s != "-9223372036854775808" {
			t.Fatalf("parseInt64(%q) leaked MinInt64 clamp", s)
		}
	})
}

// FuzzPhaseFromMarker confirms log-scraped phase values can only ever
// fabricate the two non-terminal phases the poll owns downstream:
// terminal outcomes must never be forgeable from a marker line, or a
// workload writing to the source pod log could fake a succeeded/failed
// migration.
func FuzzPhaseFromMarker(f *testing.F) {
	for _, s := range []string{
		"", "transferring", "cutover", "succeeded", "failed", "submitted",
		"dest-starting", "src-starting", "Transferring", "TRANSFERRING",
		" transferring", "transferring ", "transferring\x00", "cutover=true",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		ph, ok := phaseFromMarker(s)
		if !ok {
			if ph != "" {
				t.Fatalf("phaseFromMarker(%q) = %q with ok=false", s, ph)
			}
			return
		}
		if string(ph) != s {
			t.Fatalf("phaseFromMarker(%q) = %q, want verbatim", s, ph)
		}
		if ph != PhaseTransferring && ph != PhaseCutover {
			t.Fatalf("phaseFromMarker(%q) fabricated terminal/unexpected phase %q", s, ph)
		}
		if ph.IsTerminal() {
			t.Fatalf("phaseFromMarker(%q) fabricated terminal phase %q", s, ph)
		}
	})
}
