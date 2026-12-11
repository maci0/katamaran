package factory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/maci0/katamaran/internal/migrationmeta"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// FuzzWatcherScanMeta drives arbitrary migration-meta.json bytes (written
// by the privileged dest Job, read by the factory watcher) through the
// real scan -> OfferVM -> GetBaseVM/Config path. Cross-boundary invariants:
// (1) never panics; (2) bytes that fail json.Unmarshal into
// MigrationState are never queued (GetBaseVM stays Unavailable) and never
// recorded as seen (a later valid rewrite of the same file is still
// offered); (3) bytes that decode are served by GetBaseVM with ID,
// Hypervisor, ProxyPid, Cpu, Memory byte-identical to the decoded meta,
// and Config returns the vm_config/agent_config bytes verbatim.
func FuzzWatcherScanMeta(f *testing.F) {
	seeds := []string{
		`{"id":"abc-123","qemu_pid":1234,"qmp_socket":"/run/vc/vm/abc-123/qmp.sock","virtiofsd_pid":99,"hypervisor_state":{"Pid":42},"cpu":4,"memory":2048,"vm_config":{"a":1},"agent_config":{"b":2}}`,
		`{}`,
		`{"id":"../evil","qemu_pid":-1}`,
		`{"id":123}`,
		`{"qemu_pid":"notanumber"}`,
		`{"cpu":-5}`,
		`{"cpu":4294967296}`,
		`{"cpu":1.5}`,
		`null`,
		`[]`,
		`{"hypervisor_state":null}`,
		`{"vm_config":"notjson"}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		root := t.TempDir()
		sandboxDir := filepath.Join(root, "sandbox-1")
		if err := os.MkdirAll(sandboxDir, 0o755); err != nil {
			t.Fatal(err)
		}
		metaPath := filepath.Join(sandboxDir, migrationmeta.MigrationMetaFile)
		if err := os.WriteFile(metaPath, data, 0o600); err != nil {
			t.Fatal(err)
		}

		srv := NewServer()
		defer srv.Quit(context.Background(), &emptypb.Empty{})
		w := NewWatcher(root, srv)
		w.scan()

		var want MigrationState
		unmarshalErr := json.Unmarshal(data, &want)
		vm, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{})
		if unmarshalErr != nil {
			if err == nil {
				t.Fatalf("undecodable meta was queued and served: %+v", vm)
			}
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("GetBaseVM on undecodable meta: err=%v code=%v, want Unavailable", err, status.Code(err))
			}
			if _, seen := w.seen[metaPath]; seen {
				t.Fatalf("undecodable meta recorded as seen; a valid rewrite would never be offered")
			}
			return
		}

		// Decoded: exactly one VM queued, served with fields intact.
		if err != nil {
			t.Fatalf("decoded meta not served: err=%v (meta %+v)", err, want)
		}
		if vm.Id != want.ID || vm.ProxyPid != want.VirtiofsdPid ||
			vm.Cpu != want.CPU || vm.Memory != want.Memory {
			t.Fatalf("served VM mismatch\nwant id=%q proxy=%d cpu=%d mem=%d\ngot  id=%q proxy=%d cpu=%d mem=%d",
				want.ID, want.VirtiofsdPid, want.CPU, want.Memory,
				vm.Id, vm.ProxyPid, vm.Cpu, vm.Memory)
		}
		if string(vm.Hypervisor) != string(want.HypervisorState) {
			t.Fatalf("hypervisor mismatch: want %q got %q", want.HypervisorState, vm.Hypervisor)
		}
		// Queue drained by the serve above.
		if _, err2 := srv.GetBaseVM(context.Background(), &emptypb.Empty{}); status.Code(err2) != codes.Unavailable {
			t.Fatalf("second GetBaseVM = %v, want Unavailable (queue must drain)", err2)
		}

		// VMConfig bytes the watcher stored must come back verbatim.
		if len(want.VMConfig) > 0 {
			cfg, err := srv.Config(context.Background(), &emptypb.Empty{})
			if err != nil {
				t.Fatalf("Config after meta with vm_config: %v", err)
			}
			if string(cfg.Data) != string(want.VMConfig) || string(cfg.AgentConfig) != string(want.AgentConfig) {
				t.Fatalf("Config bytes mismatch: want vm=%q agent=%q got vm=%q agent=%q",
					want.VMConfig, want.AgentConfig, cfg.Data, cfg.AgentConfig)
			}
		}
	})
}
