package controller

import (
	"sync"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// migrationProgress tracks per-migration progress for Prometheus export.
// Keyed by migration ID. Entries are added on dispatch and removed when
// the dispatch or recover goroutine exits. The /metrics handler iterates
// this map via MigrationProgressSnapshot and emits labeled gauges.
var migrationProgress sync.Map // map[string]MigrationProgressEntry

// migrationProgressMu serialises updateProgressMetrics' load-modify-store
// sequence. sync.Map makes each Load/Store individually safe, but the RMW
// as a whole is not: two dispatch/recover goroutines for the same ID could
// interleave Load/Store and let the second Store resurrect a stale entry,
// clobbering the first update's non-zero fields (high-water semantics).
// Which interleavings can pair two writers on one ID? Two CRs bound to the
// same orchestrator ID via joinInFlight, or a metrics scrape racing a
// dispatch goroutine still draining a shared updates channel. The lock is
// held only for the map RMW (no I/O, no callbacks), so it cannot invert
// Reconciler.mu (never taken here) or block the /metrics Range for long.
var migrationProgressMu sync.Mutex

// migrationProgressDone tombstones ids whose dispatch/recover goroutine
// has exited (guarded by migrationProgressMu). A late update after that
// goroutine's Delete would otherwise resurrect the entry with no deleter.
// Bounded: cleared wholesale past maxProgressTombstones; a cleared id is
// dead beyond any in-flight update (channel drained before exit), and
// orchestrator ids are never reused, so no live migration is affected.
var migrationProgressDone = map[string]struct{}{}

const maxProgressTombstones = 4096

// MigrationProgressEntry holds per-migration metrics for Prometheus export.
type MigrationProgressEntry struct {
	Phase             string
	RAMTransferred    int64
	RAMTotal          int64
	DowntimeMS        int64
	AppliedDowntimeMS int64
	RTTMS             int64
}

func updateProgressMetrics(u orchestrator.StatusUpdate) {
	id := string(u.ID)
	if id == "" {
		return
	}
	migrationProgressMu.Lock()
	defer migrationProgressMu.Unlock()
	var e MigrationProgressEntry
	if v, ok := migrationProgress.Load(id); ok {
		// Checked assertion: only updateProgressMetrics stores here, but a
		// future writer storing another type must not panic the dispatcher.
		e, _ = v.(MigrationProgressEntry)
	} else if _, done := migrationProgressDone[id]; done {
		// A dispatch/recover goroutine already exited and deleted this
		// id (its defer releases the same mutex, so the Delete and this
		// check cannot interleave). A late update racing that exit —
		// e.g. drained from the shared updates channel — would
		// otherwise Store a fresh entry with no owner left to delete
		// it, pinning a stale /metrics series for the process life.
		// IDs are never reused (crypto-rand orchestrator ids), so a
		// tombstone can never block a legit later migration. Bounded
		// by the same workers cap as live entries: tombstones are
		// pruned when the count would exceed it (see below).
		return
	}
	e.Phase = string(u.Phase)
	if u.RAMTransferred > 0 {
		e.RAMTransferred = u.RAMTransferred
	}
	if u.RAMTotal > 0 {
		e.RAMTotal = u.RAMTotal
	}
	if u.DowntimeMS > 0 {
		e.DowntimeMS = u.DowntimeMS
	}
	if u.AppliedDowntimeMS > 0 {
		e.AppliedDowntimeMS = u.AppliedDowntimeMS
	}
	if u.RTTMS > 0 {
		e.RTTMS = u.RTTMS
	}
	migrationProgress.Store(id, e)
}

// deleteMigrationProgress removes a finished migration's entry and
// tombstones its id so a late update cannot resurrect it (see
// migrationProgressDone). Takes migrationProgressMu so the
// Delete+tombstone are atomic against updateProgressMetrics' RMW.
func deleteMigrationProgress(id string) {
	if id == "" {
		return
	}
	migrationProgressMu.Lock()
	migrationProgress.Delete(id)
	if len(migrationProgressDone) >= maxProgressTombstones {
		clear(migrationProgressDone)
	}
	migrationProgressDone[id] = struct{}{}
	migrationProgressMu.Unlock()
}

// MigrationProgressSnapshot returns a point-in-time copy of all tracked
// migration progress entries, for use by the /metrics handler.
func MigrationProgressSnapshot() map[string]MigrationProgressEntry {
	out := make(map[string]MigrationProgressEntry)
	migrationProgress.Range(func(k, v any) bool {
		key, kok := k.(string)
		entry, vok := v.(MigrationProgressEntry)
		if kok && vok {
			out[key] = entry
		}
		return true
	})
	return out
}
