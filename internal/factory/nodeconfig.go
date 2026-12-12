package factory

import (
	"context"
	"log/slog"
	"os"
	"runtime/debug"
	"time"

	"github.com/maci0/katamaran/internal/logging"
	"github.com/maci0/katamaran/internal/sandboxpersist"
)

// persistLoadState remembers the last persist.json that parsed but carried
// no usable VMConfig, by its stat signature. The poller retries every
// defaultPollInterval for the life of the factory until a usable config
// appears; re-reading and re-parsing (and re-logging the MarshalVMConfig
// failure for) the same unchanged multi-KB file on every tick is the
// repeated work FindSandboxPersist's stat fields exist to skip, mirroring
// Watcher.scan's unchanged-file fast path.
type persistLoadState struct {
	path    string
	size    int64
	modTime time.Time
}

// LoadVMConfigFromNode populates the VMConfig the Config RPC returns by
// reading any existing Kata sandbox persist.json under sbsDir (the node-wide
// Kata sbs root). If no sandbox is present yet, it starts a background
// poller that retries until one appears or ctx is cancelled (shutdown).
func LoadVMConfigFromNode(ctx context.Context, srv *Server, sbsDir string) {
	state := &persistLoadState{}
	if tryLoadFromSandboxState(srv, sbsDir, state) {
		return
	}

	slog.Info("VMConfig not yet available; starting background poller", "sandbox_dir", sbsDir, "interval_ms", logging.DurationMS(defaultPollInterval))
	go func() {
		ticker := time.NewTicker(defaultPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if tryLoadFromSandboxSafeState(srv, sbsDir, state) {
					return
				}
			}
		}
	}()
}

// tryLoadFromSandboxSafe wraps tryLoadFromSandbox with per-attempt panic
// recovery. A recover at goroutine scope would let a single panic kill the
// poller permanently, leaving VMConfig unavailable forever and every
// subsequent adoption falling back to cold start with no further signal.
// Same containment approach as Watcher.safeScan.
func tryLoadFromSandboxSafe(srv *Server, sbsDir string) (loaded bool) {
	return tryLoadFromSandboxSafeState(srv, sbsDir, &persistLoadState{})
}

func tryLoadFromSandboxSafeState(srv *Server, sbsDir string, state *persistLoadState) (loaded bool) {
	defer func() {
		if rec := recover(); rec != nil {
			RecordPanic()
			slog.Error("VMConfig poller panic", "panic", rec, "stack", string(debug.Stack()))
		}
	}()
	return tryLoadFromSandboxState(srv, sbsDir, state)
}

func tryLoadFromSandbox(srv *Server, sbsDir string) bool {
	return tryLoadFromSandboxState(srv, sbsDir, &persistLoadState{})
}

func tryLoadFromSandboxState(srv *Server, sbsDir string, state *persistLoadState) bool {
	// Skip the re-read entirely while the remembered unusable file is
	// unchanged: stat-ing one path per tick instead of ReadDir + read +
	// parse of every sandbox's persist.json. A changed (size, mtime) — a
	// rewritten persist.json — falls through and is retried.
	if state.path != "" {
		if fi, err := os.Stat(state.path); err == nil && fi.Size() == state.size && fi.ModTime().Equal(state.modTime) {
			return false
		}
		state.path = ""
	}
	persist := sandboxpersist.FindSandboxPersist(sbsDir)
	if persist == nil {
		return false
	}

	vmCfg, err := sandboxpersist.MarshalVMConfig(persist.Config.HypervisorType, persist.Config.HypervisorConfig, persist.Config.KataAgentConfig)
	if err != nil {
		// Not loaded: return false so the poller keeps retrying (a later
		// sandbox may carry a complete persist.json) instead of having
		// SetConfig'd an unusable blob and stopped the poller for good.
		slog.Warn("Cannot build VMConfig from sandbox persist.json; will keep polling", "path", persist.Path, "error", err)
		// Remember this file's signature so the next ticks skip the
		// re-read until it changes. A stat-less record (stat failed at
		// read time) keeps state empty and retries every tick as before.
		if persist.Size != 0 || !persist.ModTime.IsZero() {
			state.path, state.size, state.modTime = persist.Path, persist.Size, persist.ModTime
		}
		return false
	}
	srv.SetConfig(vmCfg, persist.Config.KataAgentConfig)
	slog.Info("VMConfig loaded from sandbox", "path", persist.Path, "size", len(vmCfg))
	return true
}
