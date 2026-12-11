package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"google.golang.org/protobuf/types/known/emptypb"
)

// TestFactoryLogsCarryOrchestratorMigrationID pins the correlation pivot:
// the meta file's sandbox ID (queue key) and the orchestrator's
// migration_id are different identifiers, and the factory's offer/serve
// lines must log both under their own names so an operator can join a
// factory drop/serve to controller/dashboard migration_id lines. Before
// this, "migration_id" carried the sandbox dir name and joined on nothing.
func TestFactoryLogsCarryOrchestratorMigrationID(t *testing.T) {
	// Not parallel: swaps slog.Default().
	orig := slog.Default()
	t.Cleanup(func() { slog.SetDefault(orig) })
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))

	srv := NewServer()
	state := MigrationState{ID: "sandbox-xyz", MigrationID: "mig-42", QEMUPid: 4242}
	srv.OfferVM(state)
	if _, err := srv.GetBaseVM(context.Background(), &emptypb.Empty{}); err != nil {
		t.Fatalf("GetBaseVM: %v", err)
	}

	var offered, served map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		switch entry["msg"] {
		case "VM offered to factory":
			offered = entry
		case "Serving VM to shim":
			served = entry
		}
	}
	for name, entry := range map[string]map[string]any{"offered": offered, "served": served} {
		if entry == nil {
			t.Fatalf("%s log line missing; logs:\n%s", name, buf.String())
		}
		if entry["migration_id"] != "mig-42" {
			t.Errorf("%s migration_id = %v, want mig-42 (orchestrator correlation ID)", name, entry["migration_id"])
		}
		if entry["sandbox_id"] != "sandbox-xyz" {
			t.Errorf("%s sandbox_id = %v, want sandbox-xyz (meta file ID / queue key)", name, entry["sandbox_id"])
		}
	}
}
