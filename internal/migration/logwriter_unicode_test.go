package migration

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"
)

// A no-newline line longer than the byte cap must be cut on a rune
// boundary: an emoji straddling byte 4096 must survive whole in one
// record, not become U+FFFD in each of two records.
func TestLogWriterByteCapCutsOnRuneBoundary(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })

	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	w := &logWriter{process: "qemu", stream: "stdout"}
	line := strings.Repeat("a", 4094) + "\U0001F600" + "tail"
	if _, err := w.Write([]byte(line)); err != nil {
		t.Fatal(err)
	}
	w.flush()

	var outputs []string
	for _, l := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var rec struct {
			Output string `json:"output"`
		}
		if err := json.Unmarshal(l, &rec); err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, rec.Output)
	}
	for i, out := range outputs {
		if !utf8.ValidString(out) {
			t.Fatalf("record %d invalid UTF-8: %q", i, out)
		}
		if strings.Contains(out, "�") {
			t.Fatalf("record %d corrupted split rune into U+FFFD: tail=%q", i, out[max(0, len(out)-16):])
		}
	}
	if joined := strings.Join(outputs, ""); joined != line {
		t.Fatalf("records reassemble to tail=%q, want %q (emoji lost at byte-cap cut)", joined[max(0, len(joined)-16):], line[max(0, len(line)-16):])
	}
}
