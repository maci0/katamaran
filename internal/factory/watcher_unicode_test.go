package factory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The same sandbox directory spelled NFD and NFC is one watched
// identity: a second directory carrying the same normalized name with
// identical bytes must not be offered again (the seen-set is keyed on
// the NFC-normalized path, so the hash fast-path hits).
func TestWatcherScanNFDThenNFCOffersOnce(t *testing.T) {
	// Not parallel: fOffered is package-global and other parallel tests offer too.
	// The fOffered delta below reads a process-global counter every
	// other factory test increments, so a parallel neighbour's offers
	// would read as this test's re-offer.
	dir := t.TempDir()
	srv := NewServer()
	watcher := NewWatcher(dir, srv)
	state := MigrationState{
		ID:              "mig-unicode",
		QEMUPid:         4321,
		HypervisorState: json.RawMessage(`{"pid":4321}`),
		CPU:             4,
		Memory:          2048,
	}
	writeMigrationMeta(t, dir, "cafe\u0301-sandbox", state) // NFD
	watcher.scan()
	assertStatus(t, srv, []wantVMStatus{{pid: 4321, cpu: 4, memory: 2048}})

	offeredBefore := fOffered.Value()
	// Same content under the NFC spelling: a distinct directory on a
	// byte-oriented filesystem, but the same normalized identity.
	writeMigrationMeta(t, dir, "caf\u00e9-sandbox", state) // NFC
	watcher.scan()
	if got := fOffered.Value(); got != offeredBefore {
		t.Fatalf("NFC twin re-offered: fOffered %d -> %d, want unchanged", offeredBefore, got)
	}
	assertStatus(t, srv, []wantVMStatus{{pid: 4321, cpu: 4, memory: 2048}})

	// Removing both spellings retracts the queued offer (path-scoped
	// retraction under the verbatim offered path).
	for _, sandbox := range []string{"cafe\u0301-sandbox", "caf\u00e9-sandbox"} {
		if err := os.RemoveAll(filepath.Join(dir, sandbox)); err != nil {
			t.Fatalf("remove %q: %v", sandbox, err)
		}
	}
	watcher.scan()
	assertStatus(t, srv, nil)
}
