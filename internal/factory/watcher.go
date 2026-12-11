package factory

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/migrationmeta"
	"golang.org/x/text/unicode/norm"
)

const (
	// defaultPollInterval is the directory scan interval. Polling is
	// simpler and sufficient for the expected event rate (one migration
	// every few seconds at most).
	defaultPollInterval = 2 * time.Second
)

// maxMigrationMetaBytes caps one migration-meta.json read. A real meta
// (IDs, PIDs, counts, plus vm_config hypervisor_state/agent_config JSON) is
// a few KB to tens of KB; the file arrives from the node-local sandbox
// tree the dest Job writes, so an unbounded os.ReadFile would let a
// hostile or corrupt sandbox dir OOM the long-lived factory on every poll
// (and, once parsed, retain oversized VMConfig blobs in the queue).
const maxMigrationMetaBytes = 1 << 20

func readMigrationMeta(metaPath string) ([]byte, error) {
	f, err := os.Open(metaPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxMigrationMetaBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxMigrationMetaBytes {
		return nil, fmt.Errorf("migration metadata %s exceeds %d bytes", metaPath, maxMigrationMetaBytes)
	}
	return data, nil
}

// Watcher polls a directory tree for new migration-meta.json files
// and offers each discovered VM to the factory Server.
type Watcher struct {
	dir    string
	server *Server
	// seen records, per migration-meta.json already offered, the content
	// fingerprint plus the size/mtime observed for that content. Keying on the path alone would treat a republish of the
	// same file (the dest sandbox directory is reused across migrations, and
	// the dest binary rewrites the file in place) as already handled, so the
	// new VM would never be offered. A changed fingerprint is a new migration
	// and is offered again. The (size, mtime) pair lets a repeated poll skip
	// the read, hash, and JSON parse entirely: stat-ing an unchanged file is
	// an order of magnitude cheaper than re-reading and re-parsing it every
	// 2s for as long as the sandbox directory lingers. The writer publishes
	// via temp+fsync+rename, so a rewrite always changes mtime_ns.
	seen map[string]seenEntry
	// consecutiveErrors counts scans that ended with at least one error. A
	// persistent error (unmounted hostPath, wrong permissions) otherwise
	// re-logs the same warning every poll interval for the life of the
	// node daemon, which buries real signal. Reset by a clean scan.
	consecutiveErrors int
}

// seenEntry is the per-path record of an already-offered migration-meta.json:
// its content fingerprint and the stat observed at read time. path is the
// verbatim meta path the offer was made under, kept for path-scoped
// retraction when the seen key is the NFC-normalized form (RetractVM
// matches the queue entry's recorded sourcePath, which stays verbatim).
type seenEntry struct {
	sum   [sha256.Size]byte
	size  int64
	mtime time.Time
	path  string
}

// NewWatcher returns a Watcher that scans dir for sandbox
// subdirectories containing migration-meta.json.
func NewWatcher(dir string, server *Server) *Watcher {
	return &Watcher{
		dir:    dir,
		server: server,
		seen:   make(map[string]seenEntry),
	}
}

// Run polls the watch directory every 2 seconds until ctx is
// cancelled. It is intended to be called in its own goroutine.
func (w *Watcher) Run(ctx context.Context) {
	slog.Info("Watcher started", "dir", w.dir)
	ticker := time.NewTicker(defaultPollInterval)
	defer ticker.Stop()

	// Do an immediate scan before the first tick.
	w.safeScan()

	for {
		select {
		case <-ctx.Done():
			slog.Info("Watcher stopped")
			return
		case <-ticker.C:
			w.safeScan()
		}
	}
}

// safeScan invokes scan with panic recovery. A panic on a malformed entry
// would otherwise kill the watcher goroutine and the factory would go
// blind to all subsequent migrations with no log signal.
func (w *Watcher) safeScan() {
	defer func() {
		if rec := recover(); rec != nil {
			fScanPanics.Add(1)
			factoryErrorsTotal.Add(1)
			// A panic recurs every poll until the malformed entry is
			// removed, so count it as a scan error too: the counter must
			// advance for every failure mode, not only typed errors.
			fScanErrors.Add(1)
			factoryErrorsTotal.Add(1)
			w.consecutiveErrors++
			slog.Error("Watcher scan panic", "dir", w.dir, "panic", rec, "stack", string(debug.Stack()), "consecutive_errors", w.consecutiveErrors)
		}
	}()
	w.scan()
}

// logTransient logs at Debug for the first few consecutive failing scans
// and escalates to Warn per logging.TransientLevel. A watch directory that
// stays unreadable (hostPath unmounted, wrong permissions) otherwise emits
// the same warning every poll interval for the life of the node daemon,
// which is exactly the noise that makes operators ignore warnings.
func (w *Watcher) logTransient(msg string, attrs ...any) {
	w.consecutiveErrors++
	fScanErrors.Add(1)
	factoryErrorsTotal.Add(1)
	slog.Log(context.Background(), logging.TransientLevel(w.consecutiveErrors), msg,
		append(attrs, "consecutive_errors", w.consecutiveErrors)...)
}

// scan walks the watch directory looking for sandbox subdirectories
// that contain a migration-meta.json file we haven't processed yet.
func (w *Watcher) scan() {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		// The directory might not exist yet (no VMs running), and that
		// case is expected and stays silent. Other errors (permissions,
		// I/O) mean we are blind to migrations and need to be visible
		// to operators.
		if os.IsNotExist(err) {
			w.consecutiveErrors = 0
			return
		}
		w.logTransient("Watcher scan failed", "dir", w.dir, "error", err)
		return
	}

	// metaSeenKey is the identity key for a meta path: the directory
	// portion NFC-normalized. Sandbox IDs are kata-generated ASCII in
	// practice, but a directory spelled NFD (written by a macOS-side
	// tool or a case/normalization-folding filesystem) and the same
	// directory spelled NFC must be one watched identity: keying the
	// seen/current maps on raw bytes would offer the same migration
	// twice (once per spelling) and never retract the stale spelling.
	// The on-disk path used for Stat/Read stays verbatim.
	metaSeenKey := func(metaPath string) string {
		dir, base := filepath.Split(metaPath)
		return norm.NFC.String(dir) + base
	}
	errored := false
	current := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		metaPath := filepath.Join(w.dir, e.Name(), migrationmeta.MigrationMetaFile)
		seenKey := metaSeenKey(metaPath)
		current[seenKey] = struct{}{}

		// Cheap unchanged check first: if (size, mtime) match the entry from
		// the poll that offered this exact content, nothing changed since
		// then, so skip the read+hash+parse. A stat miss is not an error here:
		// fall through to the read, which has to distinguish IsNotExist from
		// a real I/O failure anyway.
		if fi, serr := os.Stat(metaPath); serr == nil {
			if prev, ok := w.seen[seenKey]; ok && prev.size == fi.Size() && prev.mtime.Equal(fi.ModTime()) {
				continue
			}
		}

		data, err := readMigrationMeta(metaPath)
		if err != nil {
			// File doesn't exist (yet) in this sandbox dir, which is expected.
			// Other errors (permissions, I/O) mean we are silently blind
			// to a real migration; surface them.
			if !os.IsNotExist(err) {
				errored = true
				w.logTransient("Watcher failed to read migration metadata", "path", metaPath, "error", err)
			}
			continue
		}

		var state MigrationState
		if err := json.Unmarshal(data, &state); err != nil {
			// Deliberately NOT recorded in w.seen. A parse failure is a read
			// anomaly, not proof the migration is handled, and marking it
			// makes this migration invisible to every later scan. The writer
			// publishes via temp+fsync+rename, so the file on disk is
			// genuinely not a MigrationMeta (a crashed predecessor, a foreign
			// file, a truncated write from an older binary). Marking it seen
			// would blacklist that sandbox for the life of the daemon with no
			// retry, and the VM is then never offered for adoption. Retrying
			// costs one read per poll; logTransient keeps the warning from
			// repeating at full volume.
			errored = true
			w.logTransient("Failed to parse migration metadata", "path", metaPath, "error", err)
			// If this path was offered before, the bytes that justified
			// the offer no longer parse: the offer is superseded.
			// Retract it and drop the seen entry so the path is retried
			// once the writer publishes readable bytes again.
			if _, offered := w.seen[seenKey]; offered {
				w.server.RetractVM("", metaPath)
				delete(w.seen, seenKey)
			}
			continue
		}

		// Fingerprint the bytes that parsed, not the path. The same path is
		// rewritten when the dest sandbox directory is reused, and only a new
		// payload is a new VM; an identical rewrite is the same migration seen
		// on a later poll and must not be offered twice.
		sum := sha256.Sum256(data)
		if prev, ok := w.seen[seenKey]; ok && prev.sum == sum {
			// Identical rewrite (same payload, fresh mtime): refresh the
			// stored stat so later polls take the stat fast path again
			// instead of re-reading and re-hashing on every poll. Re-stat
			// rather than reuse a pre-read stat, for the same reason as the
			// record below: a rename landing between stat and read would
			// pair the old stat with these bytes.
			if fi, serr := os.Stat(metaPath); serr == nil {
				prev.size, prev.mtime = fi.Size(), fi.ModTime()
				w.seen[seenKey] = prev
			}
			continue
		}

		slog.Info("Discovered migration metadata", "path", metaPath, "sandbox_id", state.ID, "migration_id", state.MigrationID)
		// Record the size/mtime of the bytes just read so the next poll can
		// take the stat fast path. Re-stat rather than reuse the pre-read stat:
		// a rename landing between stat and read would pair the old stat with
		// new bytes. If this stat fails the entry simply never matches the
		// fast path and every poll falls back to the hash check.
		entry := seenEntry{sum: sum, path: metaPath}
		if fi, serr := os.Stat(metaPath); serr == nil {
			entry.size, entry.mtime = fi.Size(), fi.ModTime()
		}
		// New bytes at a previously offered path supersede the old
		// offer: retract it before SetConfig/OfferVM so FIFO order
		// never hands out the stale (possibly different-ID) entry
		// ahead of its replacement. A first sighting has no queued
		// entry from this path, so this is a no-op then.
		w.server.RetractVM("", metaPath)
		w.seen[seenKey] = entry
		if len(state.VMConfig) > 0 {
			w.server.SetConfig(state.VMConfig, state.AgentConfig)
			slog.Info("VMConfig set from migration metadata", "sandbox_id", state.ID, "migration_id", state.MigrationID)
		}
		w.server.OfferVMFrom(state, metaPath)
	}
	for seenKey, prev := range w.seen {
		if _, ok := current[seenKey]; !ok {
			delete(w.seen, seenKey)
			// The source is gone: its queued offer must not stay
			// adoptable until TTL expiry. Path-scoped so a same-ID
			// entry offered from another surviving path is kept.
			// Retract under the verbatim path the offer recorded.
			retractPath := prev.path
			if retractPath == "" {
				retractPath = seenKey
			}
			w.server.RetractVM("", retractPath)
		}
	}
	if !errored {
		w.consecutiveErrors = 0
	}
}
