// Package logging provides shared logging helpers for katamaran binaries.
package logging

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"
)

// AsciiLower folds ASCII A-Z to a-z, leaving all other bytes untouched.
// Protocol enums (log level/format, modes) are ASCII tokens: full Unicode
// lowercasing would turn "INFO" typed with a dotted İ (U+0130) into
// "i̇nfo" under Go's simple fold or "info" under a Turkish locale,
// silently accepting a distinct token, and would let "INFＯ" (fullwidth)
// drift. ASCII-only folding keeps matching byte-exact outside A-Z:
// non-ASCII input simply fails validation instead of being normalized
// into a valid enum it never spelled. Exported for protocol-enum flags
// (mode, tunnel-mode) whose consumers switch on lowercase ASCII literals.
func AsciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func parseLevel(s string) (slog.Level, bool) {
	switch s { // callers fold ASCII case via AsciiLower in SetupLogger; parseLevel stays exact-match
	case "debug":
		return slog.LevelDebug, true
	case "info":
		return slog.LevelInfo, true
	case "warn", "warning":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	default:
		return 0, false
	}
}

// TransientLevel returns the slog level for a recurring transient error that
// has now failed `consecutive` times in a row: Debug until the 10th
// consecutive occurrence, then Warn on the 10th and every 30th after that.
// Persistent failures (a flapping socket, RBAC loss) surface in production
// logs without spamming every individual retry.
func TransientLevel(consecutive int) slog.Level {
	if consecutive < 1 {
		return slog.LevelDebug
	}
	if consecutive == 10 || consecutive%30 == 0 {
		return slog.LevelWarn
	}
	return slog.LevelDebug
}

// DurationMS returns d as whole milliseconds, floored at 0, for the
// canonical "duration_ms" log field. Every duration attr in the tree
// uses this field and unit: the same wall-clock span otherwise arrives
// as "elapsed" rounded to ms in one binary, to whole seconds in another
// (source.go storage sync), and to microseconds in the controller —
// three units under one key that no log query can compare. Milliseconds
// match the metric names (*_duration_ms_total) an operator pivots from,
// so a log line and its histogram bucket share a unit. Negative spans
// (clock step between stamps) clamp to 0, matching the record*Duration
// metric guards.
func DurationMS(d time.Duration) int64 {
	if d < 0 {
		return 0
	}
	return d.Milliseconds()
}

// DurationMSCeil is DurationMS rounded up: any positive sub-millisecond
// span reports 1, not 0. Used where a truncated 0 would erase a measured
// quantity entirely (the RTT stamped on the downtime-limit marker, whose
// sibling budget in autoDowntimeMS rounds the same span up).
func DurationMSCeil(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	ms := d.Milliseconds()
	if d%time.Millisecond != 0 {
		ms++
	}
	return ms
}

// canonicalAttrs rewrites the built-in attribute names to the names
// log aggregators already index: slog emits "time", "level", and "msg" in
// JSON and "time=", "level=", "msg=" in text. ECS and most pipelines key
// on "@timestamp", "log.level", and "message", so unrewritten entries
// arrive with the text in a field nobody queries. Renaming here — once,
// for every binary — keeps that pivot available without touching call
// sites. Values are only renamed when they carry the default meaning
// (a user field literally named "msg" is indistinguishable in the
// handler anyway).
func canonicalAttrs(groups []string, a slog.Attr) slog.Attr {
	if len(groups) > 0 {
		return a
	}
	switch a.Key {
	case slog.TimeKey:
		a.Key = "@timestamp"
	case slog.LevelKey:
		a.Key = "log.level"
	case slog.MessageKey:
		a.Key = "message"
	}
	return a
}

// SetupLogger configures the default slog logger with the given format, level,
// and component name. The component is included as a default attribute on every
// log entry to distinguish services in aggregated log systems. Logs are written
// to w. Returns a non-nil error if format or level is invalid.
func SetupLogger(w io.Writer, format, level, component string) error {
	lvl, ok := parseLevel(AsciiLower(level))
	if !ok {
		return fmt.Errorf("invalid log level %q (valid: debug, info, warn, warning, error)", level)
	}
	opts := &slog.HandlerOptions{Level: lvl, ReplaceAttr: canonicalAttrs}
	var h slog.Handler
	switch AsciiLower(format) {
	case "json":
		h = slog.NewJSONHandler(w, opts)
	case "text":
		h = slog.NewTextHandler(w, opts)
	default:
		return fmt.Errorf("invalid log format %q (valid: text, json)", format)
	}
	logger := slog.New(h)
	if component != "" {
		logger = logger.With("component", component)
	}
	// KATAMARAN_MIGRATION_ID is set by the orchestrator on every source/dest
	// Job (see internal/orchestrator/native_jobs.go). Attaching it here, once
	// per binary, stamps every slog line in the Job pod with the same
	// migration_id the controller/dashboard emit, so the binaries'
	// logs join on one field. Empty or whitespace-only (human-run CLI, or a
	// padded manifest value) adds nothing: a blank correlation id would
	// stamp every line with a useless "migration_id" field that joins on
	// nothing. Trimmed, matching the env trims in katamaran-mgr and the
	// dashboard, so a padded job value still joins. docs/USAGE.md documents
	// this variable as optional and unvalidated; trimming is the validation
	// (no startup failure for a correlation id).
	if mid := strings.TrimSpace(os.Getenv("KATAMARAN_MIGRATION_ID")); mid != "" {
		logger = logger.With("migration_id", mid)
	}
	slog.SetDefault(logger)
	return nil
}
