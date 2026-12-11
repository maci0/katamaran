package migration

import (
	"sync"
	"testing"
)

// Concurrent Write/flush on one logWriter must not race or panic on the
// pending reslice. os/exec may call Write concurrently when Stdout and
// Stderr share a writer, and flush runs from the Wait goroutine; both
// touched pending unlocked and could panic with slice bounds out of
// range under -race.
func TestLogWriterConcurrentWriteFlush(t *testing.T) {
	t.Parallel()
	w := &logWriter{process: "qemu", stream: "stderr"}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_, _ = w.Write([]byte("partial line without newline"))
				w.flush()
				_, _ = w.Write([]byte("full line\n"))
			}
		}()
	}
	wg.Wait()
}
