package migration

import (
	"bytes"
	"encoding/base64"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/migcontract"
)

// FuzzDecodePodLogVMConfigMarkers drives arbitrary VMConfig/AgentConfig
// marker payloads harvested from the (source-controlled) pod log through
// decodePodLogVMConfigMarkers. Cross-boundary invariants: never panics;
// an accepted payload is exactly StdEncoding.DecodeString(payload), and
// its canonical re-encoding decodes to the identical bytes (the re-encoded
// string need not equal the input: Go's decoder accepts non-canonical
// trailing bits, e.g. "001=" for one byte, whose canonical form is
// "000=" — canonicalisation must be a fixed point, not identity); a
// rejected payload (illegal base64 or oversize) decodes to nil for that
// field only, never to a partial or neighbouring field's bytes.
func FuzzDecodePodLogVMConfigMarkers(f *testing.F) {
	seeds := []string{
		"",
		base64.StdEncoding.EncodeToString([]byte(`{"path":"/opt/kata/bin/qemu-a"}`)),
		base64.StdEncoding.EncodeToString([]byte{0x00, 0xff, 0xfe}),
		"aGVsbG8=",  // valid
		"aGVsbG8",   // truncated padding
		"aGVs!bG8=", // illegal byte
		"====", "a===", "=",
		"aGVs\nbG8=",                            // StdEncoding ignores CR/LF
		strings.Repeat("A", maxMarkerB64Size+4), // oversize
	}
	for _, s := range seeds {
		f.Add(s, s)
	}
	// One field valid, the other malformed — both directions.
	f.Add(base64.StdEncoding.EncodeToString([]byte("vm")), "!!!not-base64!!!")
	f.Add("!!!not-base64!!!", base64.StdEncoding.EncodeToString([]byte("agent")))

	f.Fuzz(func(t *testing.T, vmB64, agentB64 string) {
		// Decode failures log via the default logger; silence it so the
		// fuzzer corpus run does not spew to stderr (same effect as
		// production discard, no behaviour change to the decoder).
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })

		vmCfg, agentCfg := decodePodLogVMConfigMarkers(map[string]string{
			migcontract.VMConfigB64Marker:    vmB64,
			migcontract.AgentConfigB64Marker: agentB64,
		})

		check := func(name, payload string, got []byte) {
			if payload == "" {
				if got != nil {
					t.Fatalf("%s: empty payload decoded to %q, want nil", name, got)
				}
				return
			}
			if len(payload) > maxMarkerB64Size {
				if got != nil {
					t.Fatalf("%s: oversize payload (len=%d) decoded to %d bytes, want nil (cap %d)", name, len(payload), len(got), maxMarkerB64Size)
				}
				return
			}
			want, err := base64.StdEncoding.DecodeString(payload)
			if err != nil {
				if got != nil {
					t.Fatalf("%s: illegal base64 %s decoded to %q, want nil", name, strconv.Quote(payload), got)
				}
				return
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("%s: decoded mismatch for %s\nwant %q\ngot  %q", name, strconv.Quote(payload), want, got)
			}
			// Round-trip fixed point: the canonical re-encoding of the
			// accepted bytes must decode (through the same decoder) to
			// the identical bytes. Non-canonical inputs Go accepts
			// (non-zero trailing bits, embedded CR/LF) canonicalise
			// here; anything else means the accepted bytes were not
			// the payload's StdEncoding decoding.
			re := base64.StdEncoding.EncodeToString(got)
			again, err := base64.StdEncoding.DecodeString(re)
			if err != nil {
				t.Fatalf("%s: canonical re-encoding %q does not decode: %v", name, re, err)
			}
			if !bytes.Equal(again, got) {
				t.Fatalf("%s: canonical round-trip mismatch: %q -> %q -> %q", name, payload, got, again)
			}
			if re2 := base64.StdEncoding.EncodeToString(again); re2 != re {
				t.Fatalf("%s: canonical form not a fixed point: %q vs %q", name, re, re2)
			}
		}
		check("VMConfig", vmB64, vmCfg)
		check("AgentConfig", agentB64, agentCfg)

		// Field isolation: corrupting one field must not change the
		// other's decoded bytes.
		vm2, agent2 := decodePodLogVMConfigMarkers(map[string]string{
			migcontract.VMConfigB64Marker:    "!!!corrupt!!!",
			migcontract.AgentConfigB64Marker: agentB64,
		})
		if vm2 != nil {
			t.Fatalf("corrupt VMConfig decoded to %q, want nil", vm2)
		}
		if !bytes.Equal(agent2, agentCfg) {
			t.Fatalf("AgentConfig changed when VMConfig corrupted: %q vs %q", agent2, agentCfg)
		}
	})
}
