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

// TestWriteShimLogDropsOrphanedClusterHead pins boundLogRecord's
// cluster-fragment drop on the writeShimLog path: a cut between base
// "e" and U+0301 must not leave the mark orphaned at the head. The
// naive last-12-bytes tail of the record starts on the mark itself, so
// a regression that drops dropLeadingClusterFragment would store
// U+0301+"yyyyyyyyyy\n" instead of the asserted bytes.
func TestWriteShimLogDropsOrphanedClusterHead(t *testing.T) {
	record := []byte("xxe\u0301yyyyyyyyyy\n")
	const maxBytes = 12
	path := filepath.Join(t.TempDir(), "shim.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeShimLog(f, maxBytes, record); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := []byte("yyyyyyyyyy\n"); !bytes.Equal(got, want) {
		t.Fatalf("stored log = %q, want %q (orphaned combining mark must be dropped)", got, want)
	}
	if direct := boundLogRecord([]byte("xxe\u0301yyyyyyyyyy"), 12); string(direct) != "yyyyyyyyyy" {
		t.Fatalf("boundLogRecord = %q, want %q", direct, "yyyyyyyyyy")
	}
}
