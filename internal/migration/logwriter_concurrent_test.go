package migration

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// lockedBuffer serialises slog handler writes: JSONHandler is not safe
// for concurrent use on one bytes.Buffer, and an unguarded buffer would
// race in the harness itself, masking or mimicking a logWriter race.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Concurrent Write/flush on one logWriter must not race or panic on the
// pending reslice. os/exec may call Write concurrently when Stdout and
// Stderr share a writer, and flush runs from the Wait goroutine; both
// touched pending unlocked and could panic with slice bounds out of
// range under -race.
//
// The previous version asserted nothing beyond surviving wg.Wait() (all
// Write results discarded, output unobserved): a flush that dropped or
// duplicated pending bytes still passed. Interleaving order is
// nondeterministic, so this pins the order-independent invariants
// instead: every Write returns (len(p), nil), every emitted record is
// valid JSON with untruncated valid-UTF-8 output, and the emitted
// output bytes total exactly the non-newline input bytes — every byte
// emitted exactly once, which a lost or duplicated reslice violates.
func TestLogWriterConcurrentWriteFlush(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	logs := &lockedBuffer{}
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))

	w := &logWriter{process: "qemu", stream: "stderr"}
	partial := []byte("partial line without newline")
	full := []byte("full line\n")
	const goroutines, iterations = 8, 200

	writeErrs := make(chan string, goroutines*iterations)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				if n, err := w.Write(partial); n != len(partial) || err != nil {
					writeErrs <- "partial"
					return
				}
				w.flush()
				if n, err := w.Write(full); n != len(full) || err != nil {
					writeErrs <- "full"
					return
				}
			}
		}()
	}
	wg.Wait()
	close(writeErrs)
	for bad := range writeErrs {
		t.Fatalf("concurrent %s Write did not return (len(p), nil)", bad)
	}
	// Emit any tail still pending after the last writers finished.
	w.flush()

	wantBytes := goroutines * iterations * (len(partial) + len(full) - 1) // minus '\n'
	gotBytes := 0
	records := 0
	for _, line := range strings.Split(strings.TrimRight(logs.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		records++
		var rec struct {
			Output    string `json:"output"`
			Truncated bool   `json:"truncated"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("emitted record is not valid JSON: %v\nline: %s", err, line)
		}
		if !utf8.ValidString(rec.Output) {
			t.Fatalf("emitted output is not valid UTF-8: %q", rec.Output)
		}
		if rec.Truncated {
			t.Fatalf("short concurrent line marked truncated: %q", rec.Output)
		}
		gotBytes += len(rec.Output)
	}
	if records == 0 {
		t.Fatal("concurrent Write/flush emitted no records")
	}
	if gotBytes != wantBytes {
		t.Fatalf("emitted output bytes = %d over %d records, want %d (bytes lost or duplicated by concurrent flush)", gotBytes, records, wantBytes)
	}
	if len(w.pending) != 0 {
		t.Fatalf("pending after final flush = %d bytes, want 0", len(w.pending))
	}

	// The writer must still be usable and exact after the hammering.
	logs.mu.Lock()
	logs.buf.Reset()
	logs.mu.Unlock()
	if n, err := w.Write([]byte("after\n")); n != len("after\n") || err != nil {
		t.Fatalf("post-concurrency Write = %d, %v; want %d, nil", n, err, len("after\n"))
	}
	var rec struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(logs.String())), &rec); err != nil {
		t.Fatalf("post-concurrency record: %v", err)
	}
	if rec.Output != "after" {
		t.Fatalf("post-concurrency output = %q, want %q", rec.Output, "after")
	}
}
