package dashboard

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// PingData is one latency sample in the dashboard ping graph.
type PingData struct {
	Time    string  `json:"time"`
	Latency float64 `json:"latency"`
	Error   string  `json:"error,omitempty"`
}

// MigrationProgress carries the latest RAM transfer state for the progress bar.
type MigrationProgress struct {
	Phase          string `json:"phase"`
	RAMTransferred int64  `json:"ram_transferred"`
	RAMTotal       int64  `json:"ram_total"`
	DowntimeMS     int64  `json:"downtime_ms"`
}

// MigrationHistoryEntry records a completed migration for the history view.
type MigrationHistoryEntry struct {
	MigrationID    string `json:"migration_id"`
	Result         string `json:"result"` // "success" or "error"
	Error          string `json:"error,omitempty"`
	StartedAt      string `json:"started_at"`
	CompletedAt    string `json:"completed_at"`
	DurationMS     int64  `json:"duration_ms"`
	RAMTransferred int64  `json:"ram_transferred"`
	RAMTotal       int64  `json:"ram_total"`
	DowntimeMS     int64  `json:"downtime_ms"`
}

const maxHistoryEntries = 100

// StatusResponse is the JSON body of GET /api/status.
type StatusResponse struct {
	Version                 string                  `json:"version"`
	UptimeSeconds           int64                   `json:"uptime_seconds"`
	Migrating               bool                    `json:"migrating"`
	MigrationID             string                  `json:"migration_id,omitempty"`
	MigrationElapsedSeconds int64                   `json:"migration_elapsed_seconds,omitempty"`
	MigrationProgress       *MigrationProgress      `json:"migration_progress,omitempty"`
	LastMigrationResult     string                  `json:"last_migration_result,omitempty"`
	LastMigrationError      string                  `json:"last_migration_error,omitempty"`
	MigrationsStarted       int64                   `json:"migrations_started"`
	MigrationsSucceeded     int64                   `json:"migrations_succeeded"`
	MigrationsFailed        int64                   `json:"migrations_failed"`
	History                 []MigrationHistoryEntry `json:"history"`
	LoadgenRunning          bool                    `json:"loadgen_running"`
	LoadgenType             string                  `json:"loadgen_type,omitempty"`
	Logs                    []string                `json:"logs"`
	LogsNext                int64                   `json:"logs_next"`
	LogsReset               bool                    `json:"logs_reset"`
	Pings                   []PingData              `json:"pings"`
	PingsNext               int64                   `json:"pings_next"`
	PingsReset              bool                    `json:"pings_reset"`
}

// App holds the dashboard server state: namespace scope, orchestrator handle, migration logs, and loadgen slots.
type App struct {
	allowedImage string
	draining     atomic.Bool

	// readinessFailures counts consecutive /readyz failures for the
	// TransientLevel log escalation; reset on the first success.
	readinessFailures atomic.Int64

	// readyzProbe memoizes the last successful NodeExists result
	// (readyzCacheTTL). readyzOKAt is zero until the first success;
	// failures are never cached, so an outage is reported on the
	// next probe.
	readyzStateMu sync.Mutex
	readyzOKAt    time.Time

	// namespaces bounds every namespace-scoped read and migration to the
	// operator's allowlist. The zero value (empty allowlist) is
	// unrestricted; see newNamespaceScope.
	namespaces namespaceScope

	// orch is the orchestrator handleMigrate submits to. Set by the
	// production main() to New() (or kubeconfig fallback). Tests
	// inject a fakeOrchestrator. handleMigrate fails 503 if nil.
	// readyz also returns 503 until orch is set.
	orch orchestrator.Orchestrator

	// ids mints dashboard correlation/migration IDs (request IDs, the
	// /api/migrate migration ID). Production wiring (main) sets generateID
	// (crypto/rand: these name cluster-visible work and must not collide
	// across concurrent migrations). A replay substitutes a scripted
	// counter so the same request stream produces byte-identical IDs and
	// log lines instead of depending on OS entropy the simulator cannot
	// virtualize. Same seam shape as orchestrator.native.ids.
	ids func() string

	// clock is the wall clock handleMigrate/runOrchestrator timing and
	// /api/status elapsed fields run on. Production uses time.Now. A
	// replay substitutes a scripted reading so migrationStart, the
	// progress-log throttle, history StartedAt/CompletedAt stamps and
	// MigrationElapsedSeconds are reproducible instead of depending on
	// real elapsed time. Same seam shape as ids above; monotonicity of
	// the production clock is preserved (see setMigrationResult).
	clock func() time.Time

	// discoverer backs pod/node dropdowns and pod-mode request resolution.
	// Nil means pod-picker endpoints and pod-mode request resolution are unavailable.
	discoverer orchestrator.Discoverer

	startTime time.Time

	migrationOutput  []string
	migrationLogSeq  int64
	migrationMutex   sync.Mutex
	isMigrating      bool
	logBufferWrapped bool // true once buffer wrapping has been logged for this migration
	migrationID      string
	// recordedMigrationID is the migrationID whose terminal result
	// setMigrationResult has already recorded. A duplicate terminal
	// delivery for the same migration (replayed watch update, worker
	// panic after the terminal switch) must not double-count the
	// succeeded/failed counters or append a second history entry.
	recordedMigrationID string
	// migrateIdempotencyKeys maps a client Idempotency-Key from
	// POST /api/migrate to the dashboard migration ID it started, in
	// insertion order (key order slice is FIFO-bounded by
	// maxMigrateIdempotencyKeys). Guarded by migrationMutex: a retry
	// arriving after the first migration finished replays the recorded
	// 202 instead of starting a second migration.
	migrateIdempotencyKeys  map[string]string
	migrateIdempotencyReqs  map[string]orchestrator.Request
	migrateIdempotencyOrder []string
	migrationStart          time.Time // when the current migration began
	migrationCancel         context.CancelFunc
	// orchMigrationID is the ID Orchestrator.Apply returned for the
	// in-flight migration. handleMigrateStop passes it to
	// Orchestrator.Stop, which is what actually deletes the underlying
	// Kubernetes Jobs: the native orchestrator's poll/tail goroutines run
	// on their own Background-derived context, so migrationCancel above
	// only reaches dashboard-local state. Empty when no migration runs.
	orchMigrationID orchestrator.MigrationID

	lastMigrationResult string // "success", "error", or "" (no migration run yet)
	lastMigrationError  string // error message from the last failed migration

	// latestProgress is the most recent StatusUpdate's structured progress
	// data, surfaced to /api/status so the UI can render a progress bar.
	// Reset when a new migration starts; persists after completion so the
	// final transferred / downtime values stay visible until next run.
	latestProgress *MigrationProgress

	// Lifetime counters for observability.
	migrationsStarted   int64
	migrationsSucceeded int64
	migrationsFailed    int64

	migrationHistory []MigrationHistoryEntry
	// historyRev/histCache memoize the newest-first copy historySnapshot
	// serves: /api/status (1 Hz poll) and /api/history otherwise copy and
	// reverse up to maxHistoryEntries on every request even when nothing
	// changed. The snapshot is rebuilt only when setMigrationResult
	// appends (rev bump, under migrationMutex).
	historyRev      uint64 // bumped on every append under migrationMutex
	historyCacheRev uint64 // historyRev value historyCache was built at
	historyCache    []MigrationHistoryEntry

	pingLog        []PingData
	pingSeq        int64
	loadgenMutex   sync.Mutex
	loadgenGen     int64 // bumped on every claim and every clear; a generator clears only its own generation
	loadgenRunning bool
	loadgenType    string // "ping" or "http"; empty when not running
	loadgenCancel  context.CancelFunc
	// loadgenTarget/loadgenIdemKey identify the running generator for
	// Idempotency-Key replay: a retry of one logical start (lost 202,
	// double-click) carrying the same key, or starting the same type
	// and target already running, replays the accepted start instead
	// of a 409. Cleared when the slot clears (reset/stop paths go
	// through resetLoadgen).
	loadgenTarget  string
	loadgenIdemKey string
	// loadgenIdemKeys/loadgenIdemReqs/loadgenIdemOrder are the completed-
	// start ledger: a retry carrying a spent key after the generator
	// stopped replays the accepted start instead of spawning a fresh
	// generator and resetting the ping log. FIFO-bounded by
	// maxMigrateIdempotencyKeys. resetLoadgen must not clear this map:
	// the ledger outlives the running slot it describes.
	loadgenIdemKeys  map[string]string
	loadgenIdemReqs  map[string]string
	loadgenIdemOrder []string
}
