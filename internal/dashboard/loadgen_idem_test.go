package dashboard

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// A retry of one logical loadgen start (lost 202, double-click) carries
// the same Idempotency-Key and must replay the accepted start; the same
// key with a different target or type is a client bug (422), mirroring
// /api/migrate. A fresh key naming the running target is a new logical
// start colliding with a live one (409), not a replay. Concurrent
// duplicates with one key claim exactly one generator.
func TestLoadgen_IdempotencyKeySemantics(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(app.stopLoadgen)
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

func TestLoadgen_ConcurrentDuplicateKeyClaimsOnce(t *testing.T) {
	t.Parallel()
	app := &App{}
	t.Cleanup(app.stopLoadgen)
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
	app.loadgenMutex.Lock()
	gen := app.loadgenGen
	app.loadgenMutex.Unlock()
	app.stopLoadgen()
	// One claimed generator: generation advanced exactly once by the
	// claim (a second claim would bump it again and reset pingSeq).
	if gen != 1 {
		t.Fatalf("loadgenGen=%d, want 1 (exactly one claim)", gen)
	}
}
