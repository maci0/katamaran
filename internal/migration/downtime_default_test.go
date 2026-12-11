package migration

import (
	"context"
	"net"
	"testing"

	"github.com/maci0/katamaran/internal/migcontract"
	"github.com/maci0/katamaran/internal/qmp"
)

// TestRunSource_ZeroDowntimeUsesSharedDefault pins the zero sentinel:
// SourceConfig built directly (no CLI/CRD default in front) must program
// migcontract.DefaultDowntimeMS, not QEMU's unbounded 0.
func TestRunSource_ZeroDowntimeUsesSharedDefault(t *testing.T) {
	t.Parallel()

	sock, rec := startRecordingQMP(t, func(conn net.Conn, cmd recordedQMPCommand) string {
		switch cmd.Execute {
		case "query-block-jobs":
			return `{"return":[{"device":"mirror-drive-virtio-disk0","len":1000,"offset":1000,"ready":true,"status":"running","type":"mirror"}]}`
		case "migrate":
			return `{"return":{}}` + "\n" + `{"event":"STOP"}`
		case "query-migrate":
			return `{"return":{"status":"completed","downtime":10,"total-time":800,"setup-time":30}}`
		default:
			return `{"return":{}}`
		}
	})

	err := RunSource(context.Background(), SourceConfig{
		QMPSocket:       sock,
		DestIP:          testDestIP,
		VMIP:            testVMIP,
		DriveIDs:        []string{"drive-virtio-disk0"},
		TunnelMode:      TunnelModeNone,
		DowntimeLimitMS: 0, // omitted sentinel
		MultifdChannels: 4,
	})
	if err != nil {
		t.Fatalf("RunSource zero downtime: %v", err)
	}

	var params qmp.MigrateSetParametersArgs
	decodeRecordedArgs(t, findRecordedCommand(t, rec.Commands(), "migrate-set-parameters"), &params)
	if want := int64(migcontract.DefaultDowntimeMS); params.DowntimeLimit != want {
		t.Fatalf("downtime limit = %dms, want shared default %dms", params.DowntimeLimit, want)
	}
}
