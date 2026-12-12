package migration

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/maci0/katamaran/internal/testutil"
)

// TestStartVirtiofsd_KillsSpawnOnSocketTimeout pins the orphan fix: when
// virtiofsd spawns but never binds its socket, startVirtiofsd must kill
// the child instead of error-returning with it still running.
func TestStartVirtiofsd_KillsSpawnOnSocketTimeout(t *testing.T) {
	prevSpawn, prevWait, prevKill := spawnDetachedProcess, waitForSocket, killDetachedProcess
	t.Cleanup(func() {
		spawnDetachedProcess, waitForSocket, killDetachedProcess = prevSpawn, prevWait, prevKill
	})
	var killed int64
	spawnDetachedProcess = func(_ string, _ []string) (int64, error) { return 4242, nil }
	waitForSocket = func(_ context.Context, _ string, _ time.Duration) error {
		return errors.New("timed out after 5s")
	}
	killDetachedProcess = func(pid int64) { killed = pid }

	_, err := startVirtiofsd(context.Background(), filepath.Join(testutil.ShortTempDir(t), "v.sock"), testutil.ShortTempDir(t))
	if err == nil {
		t.Fatal("startVirtiofsd succeeded despite socket timeout")
	}
	if killed != 4242 {
		t.Fatalf("killDetachedProcess called with pid %d, want 4242 (spawned virtiofsd orphaned)", killed)
	}
}
