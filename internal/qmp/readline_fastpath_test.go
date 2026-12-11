package qmp

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

// TestReadLine_FastPathSliceStableAfterNextRead pins that a line returned
// by the fast path (empty accumulator, whole line in one ReadSlice) stays
// intact after the next readLine call. ReadSlice returns a slice into the
// bufio.Reader's internal buffer, which the next ReadSlice overwrites;
// returning it directly corrupts the caller's line (capResp in NewClient,
// unmarshaled only after further reads in some paths, and any caller
// holding the line across a second read). The slow path already copies
// via the accumulator; the fast path must not hand out reader-owned bytes.
func TestReadLine_FastPathSliceStableAfterNextRead(t *testing.T) {
	t.Parallel()
	// First line just under the 4096-byte bufio default so the fast path
	// returns it whole; second line's fills push the reader window past
	// the first line's bytes, overwriting them if they alias the buffer.
	first := `{"return":{"data":"` + strings.Repeat("a", 4000) + `"}}` + "\n"
	second := `{"return":{"data":"` + strings.Repeat("b", 4000) + `"}}` + "\n"
	c := &Client{
		r: bufio.NewReader(bytes.NewBufferString(first + second)),
	}
	line1, err := c.readLine()
	if err != nil {
		t.Fatalf("first readLine: %v", err)
	}
	if string(line1) != first {
		t.Fatalf("first line = %q, want %q", line1, first)
	}
	line2, err := c.readLine()
	if err != nil {
		t.Fatalf("second readLine: %v", err)
	}
	if string(line2) != second {
		t.Fatalf("second line = %q, want %q", line2, second)
	}
	if string(line1) != first {
		t.Fatalf("first line corrupted by second read: got %q, want %q", line1, first)
	}
}
