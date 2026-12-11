package main

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/maci0/katamaran/internal/controller"
)

// A CR-writer-controlled migration id / phase carrying control or invalid
// bytes must not emit Go %q \xNN escapes: Prometheus accepts only \\, \"
// and \n in label values and rejects the scrape otherwise.
func TestWriteProgressMetricsEscapesLabelValues(t *testing.T) {
	t.Parallel()
	snap := map[string]controller.MigrationProgressEntry{
		"mig\x01\xff\"x": {Phase: "bad\nphase", RAMTransferred: 1},
	}
	var buf bytes.Buffer
	writeProgressMetrics(&buf, snap)
	out := buf.String()
	if strings.Contains(out, `\x`) {
		t.Fatalf("exposition contains Go-only escape Prometheus rejects: %q", out)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("exposition invalid UTF-8: %q", out)
	}
	// The phase newline is escaped, so every sample stays one line.
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if strings.HasPrefix(line, "katamaran_migration_phase") &&
			strings.Contains(line, "bad\\nphase") {
			return
		}
	}
	t.Fatalf("phase line not escaped as one line: %q", out)
}
