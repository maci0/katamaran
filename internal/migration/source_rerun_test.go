package migration

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
)

// A rerun whose first attempt already issued QMP migrate (the response
// was applied but lost, or the source Job restarted with backoff) must
// not issue migrate again: QEMU rejects a second migrate while one is
// active, and a completed transfer cannot be re-driven. Mirror of the
// drive-mirror probe in RunSource: query-migrate once up front, and
// when the transfer is already active/completed skip the migrate
// command and converge on waitForMigrationComplete. Fresh sources
// (none/cancelled/failed) still issue migrate exactly once.
func TestRunSource_RerunReusesRunningMigration(t *testing.T) {
	t.Parallel()

	for _, probeStatus := range []string{"active", "completed"} {
		t.Run(probeStatus, func(t *testing.T) {
			t.Parallel()
			var queries atomic.Int32
			sock, rec := startRecordingQMP(t, func(conn net.Conn, cmd recordedQMPCommand) string {
				switch cmd.Execute {
				case "query-migrate":
					if queries.Add(1) == 1 {
						return `{"return":{"status":"` + probeStatus + `","downtime":10,"total-time":800,"setup-time":30,"ram":{"transferred":1000,"total":1000}}}`
					}
					return `{"return":{"status":"completed","downtime":10,"total-time":800,"setup-time":30}}`
				case "migrate":
					return `{"error":{"class":"GenericError","desc":"migration already active"}}`
				default:
					return `{"return":{}}`
				}
			})

			err := RunSource(context.Background(), SourceConfig{
				QMPSocket: sock, DestIP: testDestIP, VMIP: testVMIP, DriveIDs: []string{"drive-virtio-disk0"},
				SharedStorage: true, TunnelMode: TunnelModeNone, DowntimeLimitMS: 25,
			})
			if err != nil {
				t.Fatalf("RunSource rerun with %s migration: %v", probeStatus, err)
			}
			for _, cmd := range rec.Commands() {
				if cmd.Execute == "migrate" {
					t.Fatalf("rerun issued migrate for an already-%s migration; want reuse", probeStatus)
				}
			}
		})
	}
}
