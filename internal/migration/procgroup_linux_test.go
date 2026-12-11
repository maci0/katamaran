//go:build linux

package migration

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// procAlive mirrors the shim's pidAlive: /proc/<pid> exists for zombies too,
// so read the state field after the last ')'.
func procAlive(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	s := string(data)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return true
	}
	switch s[i+2] {
	case 'Z', 'X', 'x':
		return false
	}
	return true
}

// TestKillDetachedProcess_KillsGrandchildren pins the process-group kill:
// a helper the spawned child forked must die with it on a startup-failure
// kill, not survive orphaned holding whatever socket it inherited.
func TestKillDetachedProcess_KillsGrandchildren(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "grandchild.pid")
	script := "sleep 300 & echo $! > " + pidfile + "; wait"
	pid, err := spawnDetachedProcess("sh", []string{"-c", script})
	if err != nil {
		t.Fatalf("spawnDetachedProcess: %v", err)
	}
	// Cleanup even on failure: group-kill both (pid is the group leader).
	t.Cleanup(func() {
		killDetachedProcess(pid)
		if b, rerr := os.ReadFile(pidfile); rerr == nil {
			if g, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil {
				_ = killProcessTree(int64(g))
			}
		}
	})

	// Wait for the grandchild pidfile, then kill the group leader.
	var gpid int
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, rerr := os.ReadFile(pidfile)
		if rerr == nil {
			if n, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && n > 0 {
				gpid = n
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("grandchild never wrote its pidfile")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gpid == int(pid) {
		t.Fatalf("grandchild pid %d equals leader pid %d; script did not fork", gpid, pid)
	}

	killDetachedProcess(pid)

	deadline = time.Now().Add(5 * time.Second)
	for procAlive(gpid) {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d still alive 5s after group kill of leader %d (orphaned)", gpid, pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
