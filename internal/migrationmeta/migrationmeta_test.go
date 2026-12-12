package migrationmeta

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestWriteMigrationMetaFileRoundTrip pins the publish contract the factory
// watcher depends on: after the call returns, the file at the advertised path
// is the complete metadata, and no temp file is left behind.
func TestWriteMigrationMetaFileRoundTrip(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	want := MigrationMeta{
		ID:              "sandbox-1",
		QEMUPid:         4242,
		QMPSocket:       "/run/vc/vm/sandbox-1/qmp.sock",
		VirtiofsdPid:    4243,
		HypervisorState: json.RawMessage(`{"pid":4242}`),
		CPU:             8,
		Memory:          16384,
		VMConfig:        json.RawMessage(`{"HypervisorType":"qemu"}`),
		AgentConfig:     json.RawMessage(`{"Debug":true}`),
	}
	path, err := WriteMigrationMetaFile(dir, want)
	if err != nil {
		t.Fatalf("WriteMigrationMetaFile: %v", err)
	}
	if path != filepath.Join(dir, MigrationMetaFile) {
		t.Fatalf("path = %s, want %s", path, filepath.Join(dir, MigrationMetaFile))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read published metadata: %v", err)
	}
	var got MigrationMeta
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("published metadata does not parse: %v", err)
	}
	if got.ID != want.ID || got.QEMUPid != want.QEMUPid || got.QMPSocket != want.QMPSocket ||
		got.VirtiofsdPid != want.VirtiofsdPid || got.CPU != want.CPU || got.Memory != want.Memory {
		t.Fatalf("published metadata = %+v, want %+v", got, want)
	}
	// RawMessage fields must round-trip semantically: the factory feeds
	// HypervisorState/VMConfig/AgentConfig to the shim, so a dropped or
	// emptied field here silently offers a VM with no config. (MarshalIndent
	// re-indents the raw JSON, so compare decoded values, not bytes.)
	for name, pair := range map[string][2]json.RawMessage{
		"hypervisor_state": {got.HypervisorState, want.HypervisorState},
		"vm_config":        {got.VMConfig, want.VMConfig},
		"agent_config":     {got.AgentConfig, want.AgentConfig},
	} {
		var gv, wv any
		if err := json.Unmarshal(pair[0], &gv); err != nil {
			t.Fatalf("%s does not decode: %v (%s)", name, err, pair[0])
		}
		if err := json.Unmarshal(pair[1], &wv); err != nil {
			t.Fatalf("test %s does not decode: %v", name, err)
		}
		if fmt.Sprint(gv) != fmt.Sprint(wv) {
			t.Fatalf("%s = %s, want %s", name, pair[0], pair[1])
		}
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file survived the rename (stat err = %v)", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir after publish: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || e.Name() == MigrationMetaFile {
			continue
		}
		t.Fatalf("staging file %q left behind after publish", e.Name())
	}
}

// TestWriteMigrationMetaFileRejectedMarshaling pins the marshal-error path:
// meta carrying invalid JSON in a RawMessage field must fail with no
// published path and no file, rather than publishing a corrupt document the
// factory watcher would then never retry.
func TestWriteMigrationMetaFileRejectedMarshaling(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	meta := MigrationMeta{ID: "sandbox-1", HypervisorState: json.RawMessage(`{`)}
	path, err := WriteMigrationMetaFile(dir, meta)
	if err == nil {
		t.Fatal("WriteMigrationMetaFile with invalid RawMessage returned nil error")
	}
	if path != "" {
		t.Fatalf("path = %q, want empty when nothing was published", path)
	}
	if _, statErr := os.Stat(filepath.Join(dir, MigrationMetaFile)); !os.IsNotExist(statErr) {
		t.Fatalf("metadata file exists after a failed publish (stat err = %v)", statErr)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir after failed publish: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed publish left %d entries in dir, want 0", len(entries))
	}
}

// TestWriteMigrationMetaFileMissingDir pins the failure signal: a directory
// that does not exist must come back as an error with no published path, not
// as a silent no-op the caller could treat as a durable publish.
func TestWriteMigrationMetaFileMissingDir(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "absent")
	path, err := WriteMigrationMetaFile(missing, MigrationMeta{ID: "sandbox-1"})
	if err == nil {
		t.Fatal("WriteMigrationMetaFile on a missing directory returned nil error")
	}
	if path != "" {
		t.Fatalf("path = %q, want empty when nothing was published", path)
	}
	if _, statErr := os.Stat(filepath.Join(missing, MigrationMetaFile)); !os.IsNotExist(statErr) {
		t.Fatalf("metadata file exists after a failed publish (stat err = %v)", statErr)
	}
}

// TestWriteMigrationMetaFileConcurrentRewrites republishes the metadata from
// many goroutines. The factory watcher polls the same directory, so every
// observer must see one complete version and never a half-written file.
// Each write encodes its writer+sequence twice — QEMUPid and a QMPSocket
// path derived from that pid — so the observer can detect a torn publish
// that still parses as JSON: two writers interleaving one staging file
// would splice one writer's pid onto another's socket (or truncate the
// document), and an ID-only check, which is constant across writers,
// would wave it through.
func TestWriteMigrationMetaFileConcurrentRewrites(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stop := make(chan struct{})

	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				pid := int64(w*100000 + i)
				if _, err := WriteMigrationMetaFile(dir, MigrationMeta{
					ID:        "sandbox-1",
					QEMUPid:   pid,
					QMPSocket: fmt.Sprintf("/run/vc/vm/sandbox-1/qmp-%d.sock", pid),
				}); err != nil {
					t.Errorf("WriteMigrationMetaFile: %v", err)
					return
				}
			}
		}()
	}
	// A reader standing in for the factory watcher's poll loop. It yields
	// between reads so the publishers are not starved on a loaded machine.
	readDone := make(chan struct{})
	var reads atomic.Int64
	go func() {
		defer close(readDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.Gosched()
			raw, err := os.ReadFile(filepath.Join(dir, MigrationMetaFile))
			if err != nil {
				if !os.IsNotExist(err) {
					t.Errorf("read published metadata: %v", err)
				}
				continue
			}
			var got MigrationMeta
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Errorf("observer read a half-written file (%d bytes): %v", len(raw), err)
				return
			}
			if got.ID != "sandbox-1" {
				t.Errorf("observer read metadata for %q, want sandbox-1: %s", got.ID, raw)
				return
			}
			if want := fmt.Sprintf("/run/vc/vm/sandbox-1/qmp-%d.sock", got.QEMUPid); got.QMPSocket != want {
				t.Errorf("observer read a torn publish: pid=%d socket=%q, want %q: %s", got.QEMUPid, got.QMPSocket, want, raw)
				return
			}
			reads.Add(1)
		}
	}()
	// Poll instead of sleeping a fixed window: on a loaded host 500ms
	// could elapse with the observer starved (test then fails for
	// scheduling reasons, not behaviour), and on a fast host the sleep
	// is dead time. Stop once the observer has genuinely raced the
	// publishers; the deadline only bounds a truly stuck observer.
	deadline := time.Now().Add(30 * time.Second)
	for reads.Load() < 100 {
		if time.Now().After(deadline) {
			close(stop)
			wg.Wait()
			<-readDone
			t.Fatalf("observer read %d publishes in 30s, want >= 100 (publish path not exercised)", reads.Load())
		}
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()
	<-readDone

	if got := reads.Load(); got < 100 {
		t.Fatalf("observer read %d publishes, want >= 100", got)
	}
	// No staging file may survive the concurrent publishes.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != MigrationMetaFile {
			t.Fatalf("staging file %q left behind after concurrent publishes", e.Name())
		}
	}
}
