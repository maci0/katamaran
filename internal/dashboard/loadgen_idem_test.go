package dashboard

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// A retry of one logical loadgen start (lost 202, double-click) carries
// the same Idempotency-Key and must replay the accepted start; the same
// key with a different target or type is a client bug (422), mirroring
// /api/migrate. A fresh key naming the running target is a new logical
// start colliding with a live one (409), not a replay. Concurrent
// duplicates with one key claim exactly one generator.
func TestLoadgen_IdempotencyKeySemantics(t *testing.T) {
	// Not parallel: t.Setenv(PATH). The stub keeps the generator alive;
	// a real ping without CAP_NET_RAW exits at once, its resetLoadgen frees
	// the slot, and the fresh-key start below gets 202 instead of 409.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ping"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })
	start := func(path, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		if path == "/api/ping?target=192.0.2.1" || path == "/api/ping?target=192.0.2.2" {
			app.handlePingStart(w, req)
		} else {
			app.handleHTTPStart(w, req)
		}
		return w
	}

	if w := start("/api/ping?target=192.0.2.1", "key-a"); w.Code != http.StatusAccepted {
		t.Fatalf("first start: %d %s", w.Code, w.Body.String())
	}
	if w := start("/api/ping?target=192.0.2.1", "key-a"); w.Code != http.StatusAccepted {
		t.Fatalf("same key+target replay: %d %s, want 202", w.Code, w.Body.String())
	}
	if w := start("/api/ping?target=192.0.2.2", "key-a"); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("same key, different target: %d, want 422", w.Code)
	}
	if w := start("/api/httpgen?target=192.0.2.1", "key-a"); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("same key, different type: %d, want 422", w.Code)
	}
	if w := start("/api/ping?target=192.0.2.1", "key-b"); w.Code != http.StatusConflict {
		t.Fatalf("fresh key, same target: %d, want 409", w.Code)
	}
	// Keyless double-click still replays (legacy behaviour).
	if w := start("/api/ping?target=192.0.2.1", ""); w.Code != http.StatusAccepted {
		t.Fatalf("keyless same target: %d, want 202 replay", w.Code)
	}
}

// Not Parallel: the claimed generator goroutine shelling out to ping
// races the generation read below — a fast exit bumps loadgenGen via
// resetLoadgen before the assert, reporting 2 for one claim.
func TestLoadgen_ConcurrentDuplicateKeyClaimsOnce(t *testing.T) {
	// Not parallel: t.Setenv(PATH) forbids it, and a process-wide PATH
	// stub must not run beside parallel siblings (server_test.go's ping
	// tests stay non-parallel for the same reason).
	// Stub `ping` to stay alive until cancelled (mirroring the
	// server_test.go ping precedents): the real binary can exit at
	// once (e.g. no CAP_NET_RAW), and its worker's deferred
	// resetLoadgen would bump loadgenGen and clear the running slot
	// mid-race, letting a second claim through — a host-dependent flake.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ping"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })
	const n = 16
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/ping?target=192.0.2.1", nil)
			req.Header.Set("Idempotency-Key", "race-key")
			w := httptest.NewRecorder()
			app.handlePingStart(w, req)
			codes[i] = w.Code
		}(i)
	}
	wg.Wait()
	accepted := 0
	for _, c := range codes {
		if c == http.StatusAccepted {
			accepted++
		}
	}
	if accepted != n {
		t.Fatalf("accepted=%d of %d duplicate concurrent starts, want all 202 (one claim, rest replay)", accepted, n)
	}
	// One claimed generator: the test's own stopLoadgen below is the
	// only generation bump after the claim. Read the generation before
	// resetting — but the generator goroutine may exit on its own first
	// (ping binary missing or exiting instantly under load), in which
	// case its deferred resetLoadgen bumps the generation too. That is
	// cleanup, not a second claim: the ping log was reset exactly once
	// per claim, and a second claim would have reset it again. Count
	// claims via pingSeq instead: tryStartLoadgen bumps it once per
	// claim, resetLoadgen never touches it.
	app.loadgenMutex.Lock()
	seq := app.pingSeq
	gen := app.loadgenGen
	app.loadgenMutex.Unlock()
	app.stopLoadgen()
	if seq != 1 {
		t.Fatalf("pingSeq=%d, want 1 (exactly one claim)", seq)
	}
	// Generation likewise advanced exactly once by the claim (a second
	// claim would bump it again). Gen 2 means the single winner already
	// self-cleared (ping exits at once where CAP_NET_RAW is unavailable,
	// bumping gen on clear); a duplicate claim would push it to 3+.
	if gen != 1 && gen != 2 {
		t.Fatalf("loadgenGen=%d, want 1 (one claim, still running) or 2 (one claim, self-cleared)", gen)
	}
}

// stopLoadgenAndWait cancels the running generator and waits for its
// goroutine to reset the slot. stopLoadgen alone returns before the worker
// logs its "stopped" line, so that line could land in a later test's
// swapped slog.Default buffer (a data race under -race).
func stopLoadgenAndWait(t *testing.T, app *App) {
	t.Helper()
	app.stopLoadgen()
	deadline := time.Now().Add(loadgenStopWait)
	for time.Now().Before(deadline) {
		app.loadgenMutex.Lock()
		running := app.loadgenRunning
		app.loadgenMutex.Unlock()
		if !running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("load generator still running %v after stop", loadgenStopWait)
}

// loadgenStopWait covers the ping worker's cmd.WaitDelay (2s) plus slack.
const loadgenStopWait = 10 * time.Second
