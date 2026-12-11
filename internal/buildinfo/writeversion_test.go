package buildinfo

import (
	"errors"
	"testing"
)

// failingWriter fails every write, standing in for a broken stdout pipe.
type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// TestWriteVersionReportsWriteFailure pins that a failed version write
// is returned instead of discarded: callers exiting 0 on a discarded
// error would report success for output the consumer never received.
func TestWriteVersionReportsWriteFailure(t *testing.T) {
	t.Parallel()
	boom := errors.New("broken pipe")
	for _, mode := range []string{"json", "text", "auto"} {
		if err := WriteVersion(failingWriter{boom}, mode, "prog", "v1.0.0"); !errors.Is(err, boom) {
			t.Fatalf("mode %s: WriteVersion error = %v, want %v", mode, err, boom)
		}
	}
}
