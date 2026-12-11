package dashboard

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// dupTerminalOrchestrator replays a terminal status: succeeded, then
// failed, then succeeded again. A watch stream that redelivers its
// terminal update (reconnect, replayed poll) must not flip the recorded
// outcome or double-count: the first terminal record is the migration's
// result, later ones are duplicates of an already-final state.
type dupTerminalOrchestrator struct{}

func (dupTerminalOrchestrator) Apply(context.Context, orchestrator.Request) (orchestrator.MigrationID, error) {
	return "dup-term", nil
}

func (dupTerminalOrchestrator) Watch(context.Context, orchestrator.MigrationID) (<-chan orchestrator.StatusUpdate, error) {
	ch := make(chan orchestrator.StatusUpdate, 4)
	ch <- orchestrator.StatusUpdate{ID: "dup-term", Phase: orchestrator.PhaseSubmitted, When: time.Now()}
	ch <- orchestrator.StatusUpdate{ID: "dup-term", Phase: orchestrator.PhaseSucceeded, When: time.Now()}
	ch <- orchestrator.StatusUpdate{ID: "dup-term", Phase: orchestrator.PhaseFailed, When: time.Now(), Error: errors.New("late duplicate failure")}
	close(ch)
	return ch, nil
}

func (dupTerminalOrchestrator) Stop(context.Context, orchestrator.MigrationID) error { return nil }

func (dupTerminalOrchestrator) Resume(context.Context, orchestrator.MigrationID, orchestrator.Request) (bool, error) {
	return false, nil
}

func TestRunOrchestratorDuplicateTerminalRecordedOnce(t *testing.T) {
	t.Parallel()
	app := &App{isMigrating: true}
	app.runOrchestrator(context.Background(), nil, dupTerminalOrchestrator{}, orchestrator.Request{}, "dup-term", "")

	app.migrationMutex.Lock()
	defer app.migrationMutex.Unlock()
	if app.migrationsSucceeded != 1 {
		t.Fatalf("migrationsSucceeded = %d, want 1 (duplicate terminal must not re-count)", app.migrationsSucceeded)
	}
	if app.migrationsFailed != 0 {
		t.Fatalf("migrationsFailed = %d, want 0 (late duplicate must not flip the outcome)", app.migrationsFailed)
	}
	if app.lastMigrationResult != "success" {
		t.Fatalf("lastMigrationResult = %q, want success (first terminal wins)", app.lastMigrationResult)
	}
	if len(app.migrationHistory) != 1 {
		t.Fatalf("history entries = %d, want exactly 1", len(app.migrationHistory))
	}
}
