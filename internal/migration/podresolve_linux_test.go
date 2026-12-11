//go:build linux

package migration

// This file is linux-only by build tag, not by a runtime skip: the
// tests here spawn helpers with SysProcAttr.Setpgid and kill groups
// with syscall.Kill(-pid), neither of which exists on windows, so a
// runtime.GOOS check in the shared test file still fails type-check
// (vet) on darwin/windows dev hosts. The _linux suffix is the claim.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestRealProcPIDsForSandboxes_FindsSpawnedProcess exercises the production
// /proc scanner, which every resolveSandbox test bypasses via fakeProc. A
// regression in the real scanner (sandboxUUIDRe gate, literal substring match
// against the raw NUL-separated cmdline) would otherwise only surface at
// migration time on a live node as "no sandbox contains pod IP".
func TestRealProcPIDsForSandboxes_FindsSpawnedProcess(t *testing.T) {
	t.Parallel()

	// The identifier is unique per run. PIDsForSandboxes returns the LOWEST
	// pid matching the needle, so a fixed uuid makes the assertion depend on
	// whether any other helper from an earlier or concurrent run is still
	// alive: its pid wins and the test fails against a process it never
	// spawned. PIDs recycle, so a leftover is not a bounded window.
	uuid := fmt.Sprintf("11111111-2222-3333-4444-%012x", time.Now().UnixNano()&0xffffffffffff)
	// Helper whose argv carries sandbox-<uuid>: the interpreter loops so the
	// process and its cmdline stay observable until we kill it. PIDsForSandboxes
	// matches the needle literally against /proc/<pid>/cmdline.
	script := filepath.Join(t.TempDir(), "helper.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nwhile :; do sleep 1; done\n"), 0o755); err != nil {
		t.Fatalf("write helper script: %v", err)
	}
	cmd := exec.Command(script, "sandbox-"+uuid)
	// Own process group so the `sleep` children die with the interpreter:
	// killing only the shell leaves the grandchild orphaned per iteration.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn helper process: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})

	pidPath := fmt.Sprintf("/proc/%d/cmdline", cmd.Process.Pid)
	deadline := time.Now().Add(5 * time.Second)
	for {
		// The proc file may exist before exec publishes the helper's argv.
		if raw, err := os.ReadFile(pidPath); err == nil && bytes.Contains(raw, []byte("sandbox-"+uuid)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper pid %d never published its sandbox command line under /proc", cmd.Process.Pid)
		}
		time.Sleep(10 * time.Millisecond)
	}

	got := (realProc{}).PIDsForSandboxes([]string{uuid})
	pid, ok := got[uuid]
	if !ok {
		t.Fatalf("sandbox %s not resolved; got %v", uuid, got)
	}
	if pid != cmd.Process.Pid {
		t.Fatalf("sandbox %s resolved to pid %d, want %d", uuid, pid, cmd.Process.Pid)
	}

	// Unknown identifiers must be absent; invalid ones (regex gate) skipped.
	empty := (realProc{}).PIDsForSandboxes([]string{"no-such-sandbox-ffffffff", "../evil"})
	if len(empty) != 0 {
		t.Fatalf("unexpected resolutions for unknown/invalid uuids: %v", empty)
	}
}

// TestRecordSandboxMatches_MatchesNaiveNeedleSearch pins recordSandboxMatches
// to the literal-substring semantics it replaced. The scanner anchors on the
// shared "sandbox-" prefix and prefix-compares the following token; this table
// asserts the result is identical to testing bytes.Contains(raw, "sandbox-"+uuid)
// for every uuid, including the cases where the two could plausibly diverge:
// repeated anchors for one sandbox, a uuid that is a prefix of another, and
// token terminators.
func TestRecordSandboxMatches_MatchesNaiveNeedleSearch(t *testing.T) {
	t.Parallel()

	uuids := []string{"abc", "abcd", "a", "x-1.2_3", "zzz"}
	// A QEMU-like cmdline: one sandbox referenced by several args, a second
	// sandbox, and a "sandbox-" with no identifier behind it.
	raw := []byte("qemu\x00-smp\x001\x00-object\x00memory-backend-file,id=mem0,mem-path=/dev/shm/sandbox-abc/page\x00" +
		"-qmp\x00unix:path=/run/vc/vm/sandbox-abc/qmp.sock,server=on\x00" +
		"drive\x00file=/run/kata/x-x-1.2_3.img\x00" +
		"-chardev\x00socket,path=/run/vc/vm/sandbox-/x\x00" +
		"-name\x00sandbox-abcd-extra\x00")

	// Reference: what the previous per-uuid bytes.Contains loop returned.
	wantMatched := make(map[string]bool, len(uuids))
	for _, uuid := range uuids {
		if bytes.Contains(raw, []byte("sandbox-"+uuid)) {
			wantMatched[uuid] = true
		}
	}

	wanted := newProcWantSet(uuids)
	var multi []string
	recordSandboxMatches(raw, wanted, 4242, 1, &multi)

	// Exactly one process was scanned, so every resolved uuid must carry that
	// PID and nothing may be reported as a multi-process match.
	for uuid, w := range wanted.byName {
		switch {
		case wantMatched[uuid] && w.best != 4242:
			t.Errorf("uuid %q: expected a match, got best=%d", uuid, w.best)
		case !wantMatched[uuid] && w.best != 0:
			t.Errorf("uuid %q: unexpected match at pid %d", uuid, w.best)
		}
	}
	if len(multi) != 0 {
		t.Errorf("single-process scan reported multi-process matches: %v", multi)
	}

	// A second, higher-numbered process matching the same uuids must be
	// reported once each and must not displace the lower PID already recorded.
	recordSandboxMatches(raw, wanted, 5000, 2, &multi)
	for uuid, w := range wanted.byName {
		if wantMatched[uuid] && w.best != 4242 {
			t.Errorf("uuid %q: lowest PID not kept, got %d", uuid, w.best)
		}
	}
	for _, uuid := range multi {
		if !wantMatched[uuid] {
			t.Errorf("multi-match reported for unmatched uuid %q", uuid)
		}
	}
	if want := len(wantMatched); len(multi) != want {
		t.Errorf("multi-match list = %v, want one entry per matched uuid (%d)", multi, want)
	}
}

// TestReadProcCmdline covers the reused-buffer reader the /proc walk depends
// on. The empty-file case is the load-bearing one: a kernel thread or zombie
// has a zero-length cmdline, which must read as an empty result and not as an
// error, and must not leave stale bytes from the previous process in the
// buffer. A payload larger than the buffer's initial capacity covers the growth
// path.
func TestReadProcCmdline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	long := bytes.Repeat([]byte("qemu-system-x86_64\x00"), 4096) // ~76 KiB, past initialCmdlineBufSize
	empty := dir + "/empty"
	longPath := dir + "/long"
	small := dir + "/small"
	for path, content := range map[string][]byte{empty: nil, longPath: long, small: []byte("a\x00b\x00")} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	var buf []byte
	// The long file grows the buffer; the empty and small files that follow
	// must see only their own bytes.
	if got, err := readProcCmdline(longPath, &buf); err != nil {
		t.Fatalf("read long: %v", err)
	} else if !bytes.Equal(got, long) {
		t.Fatalf("long read returned %d bytes, want %d", len(got), len(long))
	}
	if cap(buf) < len(long) {
		t.Fatalf("buffer capacity %d did not grow to hold %d bytes", cap(buf), len(long))
	}

	if got, err := readProcCmdline(empty, &buf); err != nil {
		t.Fatalf("read empty: unexpected error %v", err)
	} else if len(got) != 0 {
		t.Fatalf("empty read returned %d bytes (%q), want 0: stale buffer contents leaked", len(got), got)
	}

	if got, err := readProcCmdline(small, &buf); err != nil {
		t.Fatalf("read small: %v", err)
	} else if string(got) != "a\x00b\x00" {
		t.Fatalf("small read = %q, want %q", got, "a\x00b\x00")
	}

	if _, err := readProcCmdline(dir+"/does-not-exist", &buf); err == nil {
		t.Fatal("read of a missing file returned no error")
	}

	// A file past maxCmdlineBytes must fail fast instead of growing the
	// reused buffer without bound; the /proc caller skips the process.
	bigPath := dir + "/big"
	if err := os.WriteFile(bigPath, make([]byte, maxCmdlineBytes+1), 0o600); err != nil {
		t.Fatalf("write big: %v", err)
	}
	if _, err := readProcCmdline(bigPath, &buf); err == nil {
		t.Fatal("read past maxCmdlineBytes returned no error")
	}
}
