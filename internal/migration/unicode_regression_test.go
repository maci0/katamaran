package migration

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestLogWriterPreservesLineWithInvalidByte(t *testing.T) {
	// Not parallel: swaps the process-global slog default, racing any
	// parallel test that logs (e.g. TestTransformCmdline_PathSubstitutions).
	var logs bytes.Buffer
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	w := &logWriter{process: "qemu", stream: "stdout"}
	w.Write([]byte("prefix \xe9 suffix\n"))
	var got struct {
		Output    string `json:"output"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal(logs.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Output, "prefix") || !strings.Contains(got.Output, "suffix") {
		t.Fatalf("output %q lost valid text around invalid byte", got.Output)
	}
	if !got.Truncated {
		t.Fatal("expected truncated=true for sanitized line")
	}
}

func TestLogWriterLongLineWithEarlyInvalidByte(t *testing.T) {
	// Not parallel: swaps the process-global slog default (see above).
	var logs bytes.Buffer
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	w := &logWriter{process: "qemu", stream: "stdout"}
	data := append([]byte("\xe9"), bytes.Repeat([]byte("x"), 5000)...)
	data = append(data, '\n')
	w.Write(data)
	if logs.Len() == 0 {
		t.Fatal("long line with early invalid byte dropped entirely")
	}
}

func TestValidateDestConfigRejectsBadSandboxID(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"../evil", "a/b", "a\\b", "..", "caf\xc3\xa9", "a..b", "bad\x00id", "x\xe2\x80\x8d"} {
		err := ValidateDestConfig(DestConfig{DriveIDs: []string{"drive-virtio-disk0"}, SandboxID: id})
		if err == nil {
			t.Errorf("SandboxID %q accepted, want rejection", id)
			continue
		}
		// The CLI maps ErrInvalidConfig to exit 2 vs 1; a rejection
		// that loses the sentinel silently changes the exit code.
		if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), "--sandbox-id") {
			t.Errorf("SandboxID %q error = %v, want ErrInvalidConfig naming --sandbox-id", id, err)
		}
	}
	if err := ValidateDestConfig(DestConfig{DriveIDs: []string{"drive-virtio-disk0"}, SandboxID: "katamaran-dest"}); err != nil {
		t.Errorf("valid SandboxID rejected: %v", err)
	}
}

func TestParsePodRefRejectsNonASCII(t *testing.T) {
	t.Parallel()
	// parsePodRef is a DNS-1123 gate: the NFD spelling (e + combining
	// acute) must be rejected outright, not canonicalized through.
	// Letting it pass would let a non-ASCII ref reach the apiserver as
	// a name no DNS-1123 lookup can resolve. The previous form passed
	// on both branches (return on error, NFC assert on success) and
	// pinned neither behavior.
	if ns, pod, err := parsePodRef("cafe\u0301-ns/cafe\u0301-0"); err == nil {
		t.Fatalf("parsePodRef accepted non-ASCII NFD ref as (%q, %q), want DNS-1123 rejection", ns, pod)
	} else if ns != "" || pod != "" {
		t.Fatalf("rejected ref returned (%q, %q), want empty pair", ns, pod)
	}
	ns, pod, err := parsePodRef("cafe-ns/cafe-0")
	if err != nil {
		t.Fatalf("parsePodRef(ASCII twin cafe-ns/cafe-0): %v", err)
	}
	if ns != "cafe-ns" || pod != "cafe-0" {
		t.Fatalf("parsePodRef ASCII = %q/%q, want cafe-ns/cafe-0", ns, pod)
	}
}
