//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"
)

// TestWriteShimLogSanitizesInvalidBytes: a record with an interior
// invalid byte must be stored as valid UTF-8 with the suffix preserved,
// and the maxBytes bound must still hold after U+FFFD expansion.
func TestWriteShimLogSanitizesInvalidBytes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		record   []byte
		maxBytes int64
	}{
		{"interior bad byte small", []byte("ok \xff tail\n"), 64},
		{"expansion exceeds bound", []byte("a\xffb\xffc\xffd\xffe\xfff tail\n"), 8},
	} {
		path := filepath.Join(t.TempDir(), "shim.log")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeShimLog(f, tc.maxBytes, tc.record); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !utf8.Valid(got) {
			t.Errorf("%s: stored log %q invalid UTF-8", tc.name, got)
		}
		if int64(len(got)) > tc.maxBytes {
			t.Errorf("%s: stored log %d bytes exceeds bound %d: %q", tc.name, len(got), tc.maxBytes, got)
		}
	}
	// Exact content for the small case: suffix after the bad byte kept.
	path := filepath.Join(t.TempDir(), "shim.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeShimLog(f, 64, []byte("ok \xff tail\n")); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	got, _ := os.ReadFile(path)
	if want := []byte("ok � tail\n"); !bytes.Equal(got, want) {
		t.Fatalf("stored log = %q, want %q", got, want)
	}
}
