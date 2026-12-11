package factory

import (
	"os"
	"path/filepath"
	"testing"
)

// Not parallel: offer counters are process-global (see
// watcher_unicode_test.go).
//
// An offer tagged with the NFD sandbox path must retract when the same
// sandbox is republished under its NFC twin: the watcher's seen-set is
// NFC-keyed, so it retracts by the twin's path, and a raw-byte queue
// compare left the stale (dead-QEMU) offer queued ahead of its
// replacement.
func TestWatcherRetractNFDEntryByNFCTwinPath(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer()
	w := NewWatcher(dir, srv)
	writeMigrationMeta(t, dir, "cafe\u0301-sandbox", MigrationState{ID: "old-1", QEMUPid: 1111, CPU: 1, Memory: 1024})
	w.scan()
	assertStatus(t, srv, []wantVMStatus{{pid: 1111, cpu: 1, memory: 1024}})

	os.RemoveAll(filepath.Join(dir, "cafe\u0301-sandbox"))
	writeMigrationMeta(t, dir, "caf\u00e9-sandbox", MigrationState{ID: "new-22", QEMUPid: 22222, CPU: 2, Memory: 2048})
	w.scan()
	assertStatus(t, srv, []wantVMStatus{{pid: 22222, cpu: 2, memory: 2048}})

	// Removal of the twin retracts the replacement too.
	os.RemoveAll(filepath.Join(dir, "caf\u00e9-sandbox"))
	w.scan()
	assertStatus(t, srv, nil)
}

// RetractVM by path must match canonically-equivalent spellings in
// both directions, while a byID-only retract and a non-matching path
// keep their exact behavior.
func TestRetractVMNFCPathEquivalence(t *testing.T) {
	t.Parallel()
	srv := NewServer()
	srv.OfferVMFrom(MigrationState{ID: "mig-nfd", QEMUPid: 1111}, "/sandboxes/cafe\u0301-sandbox/migration-meta.json")
	if dropped := srv.RetractVM("", "/sandboxes/caf\u00e9-sandbox/migration-meta.json"); len(dropped) != 1 || dropped[0] != "mig-nfd" {
		t.Fatalf("NFC retract of NFD offer dropped %v, want [mig-nfd]", dropped)
	}
	srv.OfferVMFrom(MigrationState{ID: "mig-nfc", QEMUPid: 2222}, "/sandboxes/other/migration-meta.json")
	if dropped := srv.RetractVM("", "/sandboxes/caf\u00e9-sandbox/migration-meta.json"); len(dropped) != 0 {
		t.Fatalf("non-matching path retract dropped %v, want none", dropped)
	}
	if dropped := srv.RetractVM("mig-nfc", ""); len(dropped) != 1 {
		t.Fatalf("byID retract dropped %v, want [mig-nfc]", dropped)
	}
}
