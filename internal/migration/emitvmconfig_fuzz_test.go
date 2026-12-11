package migration

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/maci0/katamaran/internal/migcontract"
	"github.com/maci0/katamaran/internal/sandboxpersist"
)

// FuzzEmitVMConfigFrom drives arbitrary persist.json bytes through the
// source-side marker emitter: Kata-written node-local state that crosses
// a trust boundary into log markers consumed by the dest binary and
// factory. Invariants: (1) never panics; (2) bytes that fail to decode,
// or decode with a HypervisorState.Pid != qemuPID, emit nothing and
// return false; (3) a matching persist with a usable HypervisorConfig
// emits exactly one VMConfig and one AgentConfig marker line whose
// base64 payloads decode to the config blobs verbatim (VMConfig via
// MarshalVMConfig, AgentConfig raw); (4) a matching persist whose
// HypervisorConfig is empty reports matched but emits nothing (the
// dest then falls back to cold start, loudly in its own logs).
func FuzzEmitVMConfigFrom(f *testing.F) {
	seeds := [][]byte{
		[]byte(`{"HypervisorState":{"Pid":4242},"Config":{"HypervisorType":"qemu","HypervisorConfig":{"path":"/opt/kata/bin/qemu-a"},"KataAgentConfig":{"debug":true}}}`),
		[]byte(`{"HypervisorState":{"Pid":9999},"Config":{"HypervisorType":"qemu"}}`),
		[]byte(`{}`),
		[]byte(`{"HypervisorState":{"Pid":"4242"}}`),
		[]byte(`{"HypervisorState":"x"}`),
		[]byte(`{"Config":{"HypervisorType":123}}`),
		[]byte(`null`),
		[]byte(`[]`),
		[]byte(`not json`),
		[]byte(``),
	}
	for _, s := range seeds {
		f.Add(s, 4242)
	}
	f.Add(seeds[0], 0)
	f.Add(seeds[0], -1)

	f.Fuzz(func(t *testing.T, raw []byte, qemuPID int) {
		var buf bytes.Buffer
		matched := emitVMConfigFrom(raw, qemuPID, "sb-fuzz", &buf)

		var persist struct {
			HypervisorState struct {
				Pid int `json:"Pid"`
			} `json:"HypervisorState"`
			Config sandboxpersist.KataPersistConfig `json:"Config"`
		}
		if err := json.Unmarshal(raw, &persist); err != nil {
			if matched || buf.Len() != 0 {
				t.Fatalf("undecodable persist %q emitted matched=%v out=%q", raw, matched, buf.String())
			}
			return
		}
		if persist.HypervisorState.Pid != qemuPID {
			if matched || buf.Len() != 0 {
				t.Fatalf("non-matching pid persist %q (qemuPID=%d) emitted matched=%v out=%q", raw, qemuPID, matched, buf.String())
			}
			return
		}
		if !matched {
			t.Fatalf("matching persist %q (qemuPID=%d) not emitted", raw, qemuPID)
		}
		if len(persist.Config.HypervisorConfig) == 0 {
			// MarshalVMConfig rejects empty config; emitVMConfigFrom must
			// report matched (PID owned the VM) but emit no markers, so
			// downstream never decodes a present-but-broken VMConfig.
			if buf.Len() != 0 {
				t.Fatalf("matching persist %q with empty HypervisorConfig emitted %q, want no markers", raw, buf.String())
			}
			return
		}
		vmPayloads := markerLines(t, buf.String(), migcontract.VMConfigB64Marker)
		agentPayloads := markerLines(t, buf.String(), migcontract.AgentConfigB64Marker)
		wantVM, merr := sandboxpersist.MarshalVMConfig(persist.Config.HypervisorType, persist.Config.HypervisorConfig, persist.Config.KataAgentConfig)
		if merr != nil {
			if len(vmPayloads) != 0 || len(agentPayloads) != 0 {
				t.Fatalf("unusable VMConfig persist %q (qemuPID=%d) emitted vm markers=%d agent markers=%d out=%q; want none", raw, qemuPID, len(vmPayloads), len(agentPayloads), buf.String())
			}
			return
		}
		if len(vmPayloads) != 1 || len(agentPayloads) != 1 {
			t.Fatalf("matching persist %q: vm markers=%d agent markers=%d out=%q", raw, len(vmPayloads), len(agentPayloads), buf.String())
		}
		vmRaw, err := base64.StdEncoding.DecodeString(vmPayloads[0])
		if err != nil {
			t.Fatalf("VMConfig marker not valid base64: %v", err)
		}

		if !bytes.Equal(vmRaw, wantVM) {
			t.Fatalf("VMConfig marker payload mismatch\nwant %s\ngot  %s", wantVM, vmRaw)
		}
		agentRaw, err := base64.StdEncoding.DecodeString(agentPayloads[0])
		if err != nil {
			t.Fatalf("AgentConfig marker not valid base64: %v", err)
		}
		// A nil/empty KataAgentConfig marshals through MarshalVMConfig as
		// null but is re-emitted base64 of the raw bytes themselves; an
		// absent blob decodes to empty.
		if len(persist.Config.KataAgentConfig) == 0 {
			if len(agentRaw) != 0 {
				t.Fatalf("empty agent config marker decoded to %q, want empty", agentRaw)
			}
		} else if !bytes.Equal(agentRaw, persist.Config.KataAgentConfig) {
			t.Fatalf("AgentConfig marker mismatch\nwant %s\ngot  %s", persist.Config.KataAgentConfig, agentRaw)
		}
		if !strings.HasSuffix(buf.String(), "\n") {
			t.Fatalf("marker output missing trailing newline: %q", buf.String())
		}
	})
}
