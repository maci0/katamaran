package dashboard

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// waitLoadgenStopped blocks until the running slot clears (stop or natural
// exit calls resetLoadgen asynchronously from the generator goroutine).
func waitLoadgenStopped(t *testing.T, app *App) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		app.loadgenMutex.Lock()
		running := app.loadgenRunning
		app.loadgenMutex.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("load generator still running after deadline")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func loadgenGen(app *App) int64 {
	app.loadgenMutex.Lock()
	defer app.loadgenMutex.Unlock()
	return app.loadgenGen
}

func startHTTPGen(app *App, target, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/httpgen?target="+target, nil)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	app.handleHTTPStart(w, req)
	return w
}

func stopLoadgen(app *App) {
	req := httptest.NewRequest(http.MethodPost, "/api/httpgen/stop", nil)
	w := httptest.NewRecorder()
	app.handleLoadgenStop(w, req)
}

// A retry of one logical loadgen start (lost 202) can arrive after the
// generator stopped. Reusing the spent Idempotency-Key must replay the
// accepted start, not spawn a fresh generator (which would reset the
// ping log) for a start that already ran.
func TestHandleHTTPStart_IdempotencyKeyReplayAfterStop(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })

	w1 := startHTTPGen(app, "192.0.2.1", "key-A")
	if w1.Code != http.StatusAccepted {
		t.Fatalf("first start: status=%d, want 202 (body=%s)", w1.Code, w1.Body.String())
	}
	stopLoadgen(app)
	waitLoadgenStopped(t, app)

	genBefore := loadgenGen(app)
	w2 := startHTTPGen(app, "192.0.2.1", "key-A")
	if w2.Code != http.StatusAccepted {
		t.Fatalf("retry after stop: status=%d, want 202 replay (body=%s)", w2.Code, w2.Body.String())
	}
	if got := loadgenGen(app); got != genBefore {
		t.Fatalf("retry spawned a fresh generator (gen %d -> %d), want replay only", genBefore, got)
	}
	app.loadgenMutex.Lock()
	running := app.loadgenRunning
	app.loadgenMutex.Unlock()
	if running {
		t.Fatal("retry after stop left a generator running, want replay only")
	}
}

// The same Idempotency-Key spent on a different target is a client bug,
// not a replay: reject 422 both while the first generator runs and
// after it stops, instead of silently adopting or respawning.
func TestHandleHTTPStart_IdempotencyKeyMismatchRejected(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })

	w1 := startHTTPGen(app, "192.0.2.1", "key-B")
	if w1.Code != http.StatusAccepted {
		t.Fatalf("first start: status=%d, want 202 (body=%s)", w1.Code, w1.Body.String())
	}
	wRunning := startHTTPGen(app, "192.0.2.2", "key-B")
	if wRunning.Code != http.StatusUnprocessableEntity {
		t.Fatalf("same key, different target while running: status=%d, want 422 (body=%s)", wRunning.Code, wRunning.Body.String())
	}
	stopLoadgen(app)
	waitLoadgenStopped(t, app)
	wDone := startHTTPGen(app, "192.0.2.2", "key-B")
	if wDone.Code != http.StatusUnprocessableEntity {
		t.Fatalf("same key, different target after stop: status=%d, want 422 (body=%s)", wDone.Code, wDone.Body.String())
	}
}

// A fresh key (a new logical start) after the previous generator stopped
// must still start normally: the ledger replays spent keys only.
func TestHandleHTTPStart_NewKeyStartsAfterPreviousStops(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(func() { stopLoadgenAndWait(t, app) })

	if w := startHTTPGen(app, "192.0.2.1", "key-C1"); w.Code != http.StatusAccepted {
		t.Fatalf("first start: status=%d, want 202 (body=%s)", w.Code, w.Body.String())
	}
	stopLoadgen(app)
	waitLoadgenStopped(t, app)
	genBefore := loadgenGen(app)
	if w := startHTTPGen(app, "192.0.2.1", "key-C2"); w.Code != http.StatusAccepted {
		t.Fatalf("new-key start: status=%d, want 202 (body=%s)", w.Code, w.Body.String())
	}
	if got := loadgenGen(app); got == genBefore {
		t.Fatal("new-key start did not claim a fresh generator generation")
	}
}
