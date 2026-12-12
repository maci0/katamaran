package migration

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/maci0/katamaran/internal/logging"
)

func TestSanitizeInvalidUTF8(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"valid é \U0001f600", "valid é \U0001f600"},
		{"ok \xff tail-valid", "ok � tail-valid"},
		{"prefix-\xff\xfe-suffix", "prefix-�-suffix"}, // run of bad bytes -> one FFFD
		{"a\xc3", "a�"},       // truncated 2-byte sequence at tail
		{"\xf0\x9f\x98", "�"}, // truncated 4-byte prefix -> one FFFD
		{"genuine � kept", "genuine � kept"},
		{"", ""},
	} {
		if got := logging.SanitizeUTF8(tc.in); got != tc.want {
			t.Errorf("logging.SanitizeUTF8(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if got := logging.SanitizeUTF8(tc.in); !utf8.ValidString(got) {
			t.Errorf("logging.SanitizeUTF8(%q) = %q invalid", tc.in, got)
		}
	}
}

// TestLogWriterPreservesValidSuffixAfterInvalidByte pins the destspawn
// fix: an interior invalid byte must not discard the valid text after it
// (the old tail-trim-until-Valid loop dropped everything down to the bad
// byte).
func TestLogWriterPreservesValidSuffixAfterInvalidByte(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	input := "ok \xff tail-valid\n"
	if _, err := (&logWriter{process: "qemu", stream: "stdout"}).Write([]byte(input)); err != nil {
		t.Fatal(err)
	}
	var record struct {
		Output    string `json:"output"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if want := "ok � tail-valid"; record.Output != want || !record.Truncated {
		t.Fatalf("output = %q truncated=%v, want %q true", record.Output, record.Truncated, want)
	}
}

func TestCappedCommandOutputSanitizesInvalidBytes(t *testing.T) {
	t.Parallel()
	var out cappedCommandOutput
	_, _ = out.Write([]byte("abc\xffdef"))
	if got := out.String(); got != "abc�def" {
		t.Fatalf("untruncated invalid output = %q, want sanitized", got)
	}
	// Truncated at the byte cap with an invalid byte before the cap: the
	// kept prefix must be valid UTF-8, not merely trimmed at the tail.
	out = cappedCommandOutput{}
	_, _ = out.Write([]byte(strings.Repeat("x", 10) + "\xff" + strings.Repeat("y", maxCommandOutputBytes)))
	got := out.String()
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "... [truncated]") {
		t.Fatalf("truncated output valid=%v suffix=%q", utf8.ValidString(got), got[len(got)-20:])
	}
	if !strings.Contains(got, "�") {
		t.Fatal("truncated output dropped the invalid byte instead of replacing it")
	}
}
