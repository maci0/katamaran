package logging

import (
	"io"
	"log/slog"
	"testing"
)

func TestAsciiLowerLeavesNonASCII(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"INFO":        "info",
		"Info":        "info",
		"İ":           "İ", // U+0130 must not fold to i
		"INFÖ":        "infÖ",
		"ＴＥＸＴ":        "ＴＥＸＴ",
		"already-low": "already-low",
	}
	for in, want := range cases {
		if got := AsciiLower(in); got != want {
			t.Errorf("AsciiLower(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSetupLoggerRejectsTurkishDottedI(t *testing.T) {
	orig := slog.Default()
	t.Cleanup(func() { slog.SetDefault(orig) })
	// "\u0130NFO" with dotted capital I must not become a valid level.
	if err := SetupLogger(io.Discard, "text", "\u0130NFO", "test"); err == nil {
		t.Fatal("SetupLogger accepted İNFO as info")
	}
	if err := SetupLogger(io.Discard, "TEXT", "INFO", "test"); err != nil {
		t.Fatalf("SetupLogger rejected ASCII TEXT/INFO: %v", err)
	}
}
