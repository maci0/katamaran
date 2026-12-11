package main

import (
	"time"

	"github.com/maci0/katamaran/internal/orchestrator"
)

// formatStatusTime renders an update's instant in UTC. A zero When
// renders empty rather than year 1, which consumers would read as a
// real (sortably ancient) instant. The six-digit fraction is fixed
// width so lexicographic order matches instant order (millisecond
// precision collapsed sub-millisecond-distinct updates onto one
// string); it stays RFC3339-parseable, unlike RFC3339Nano's trimmed
// trailing zeros.
func formatStatusTime(when time.Time) string {
	if when.IsZero() {
		return ""
	}
	return when.UTC().Format("2006-01-02T15:04:05.000000Z07:00")
}

type statusOutput struct {
	ID                orchestrator.MigrationID `json:"id"`
	Phase             orchestrator.StatusPhase `json:"phase"`
	Time              string                   `json:"time"`
	Msg               string                   `json:"msg,omitempty"`
	Err               string                   `json:"err,omitempty"`
	RAMTransferred    int64                    `json:"ram_transferred,omitempty"`
	RAMTotal          int64                    `json:"ram_total,omitempty"`
	DowntimeMS        int64                    `json:"downtime_ms,omitempty"`
	AppliedDowntimeMS int64                    `json:"applied_downtime_ms,omitempty"`
	RTTMS             int64                    `json:"rtt_ms,omitempty"`
	AutoDowntime      bool                     `json:"auto_downtime,omitempty"`
}

func newStatusOutput(u orchestrator.StatusUpdate) statusOutput {
	out := statusOutput{
		ID:    u.ID,
		Phase: u.Phase,
		// Empty for a zero When: rendering year 1 ("0001-01-01T…") makes
		// an un-stamped update indistinguishable from a real instant a
		// consumer could sort or expire against. Every other stamp in
		// the codebase falls back to a live clock reading before
		// formatting; this CLI surface has no clock of its own, so it
		// stays empty (omitempty is absent, so "" is explicit).
		Time:              formatStatusTime(u.When),
		Msg:               u.Message,
		RAMTransferred:    u.RAMTransferred,
		RAMTotal:          u.RAMTotal,
		DowntimeMS:        u.DowntimeMS,
		AppliedDowntimeMS: u.AppliedDowntimeMS,
		RTTMS:             u.RTTMS,
		AutoDowntime:      u.AutoDowntime,
	}
	if u.Error != nil {
		out.Err = u.Error.Error()
	}
	return out
}
