// Package sandboxpersist is the Kata per-sandbox persist.json contract
// shared by the three components that read or re-emit it:
//
//   - internal/migration (source) emits VMConfig from the source sandbox's
//     persist.json as a KATAMARAN_VMCONFIG_B64 marker,
//   - internal/migration (dest) enriches migration-meta.json from any
//     sandbox persist.json on the destination node, and
//   - internal/factory serves the loaded VMConfig to adopting Kata shims.
//
// The types live here, in a leaf package with no katamaran imports, so the
// factory does not depend on the migration engine merely to read a node
// file, and the persist.json shape has exactly one definition.
package sandboxpersist

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// MaxPersistBytes caps one persist.json read. A real persist.json (hypervisor
// state plus config blobs) is a few KB; the file arrives from the node-local
// sandbox tree, and both callers read it in long-lived processes (the
// factory polls it every 2s for the life of the node daemon), so an unbounded
// os.ReadFile would let a hostile or corrupt sandbox dir OOM the reader on
// every poll. Same bound as the factory watcher's migration-meta.json read.
const MaxPersistBytes = 1 << 20

// Root is where Kata stages per-sandbox state directories, each holding a
// persist.json. Var (not const) so tests can point it at a temp dir instead
// of the node-wide runtime path.
var Root = "/run/vc/sbs"

// ReadPersist reads path; see MaxPersistBytes.
func ReadPersist(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, MaxPersistBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxPersistBytes {
		return nil, fmt.Errorf("persist.json %s exceeds %d bytes", path, MaxPersistBytes)
	}
	return data, nil
}

// KataPersistConfig is the subset of Kata's per-sandbox persist.json Config
// object shared by every reader of that file. Keep field tags identical to
// Kata's marshalling.
type KataPersistConfig struct {
	HypervisorType   string          `json:"HypervisorType"`
	HypervisorConfig json.RawMessage `json:"HypervisorConfig"`
	KataAgentConfig  json.RawMessage `json:"KataAgentConfig"`
}

// SandboxPersist is a parsed Kata per-sandbox persist.json: exactly the
// fields katamaran reads when enriching migration-meta (dest) or serving
// VMConfig to adopters.
type SandboxPersist struct {
	// Path is the file the struct was parsed from.
	Path string
	// Size and ModTime are the stat observed at read time, so a poller
	// retrying an unusable VMConfig (no HypervisorConfig) can skip
	// re-reading and re-parsing the same unchanged file every tick.
	// Zero when the stat failed.
	Size    int64
	ModTime time.Time
	// HypervisorState is Kata's hypervisor state blob, passed through
	// uninterpreted into migration-meta.json.
	HypervisorState json.RawMessage   `json:"HypervisorState"`
	Config          KataPersistConfig `json:"Config"`
}

// FindSandboxPersist scans root for any sandbox subdirectory holding a
// readable persist.json and returns the first one that parses. Sandboxes on
// one node share VMConfig state (same Kata version + config), so "first" is
// sufficient for every caller. Unreadable or malformed entries are skipped
// with a warning. Returns nil when no sandbox has a usable persist.json,
// including when root itself does not exist.
func FindSandboxPersist(root string) *SandboxPersist {
	entries, err := os.ReadDir(root)
	if err != nil {
		// A missing root is the normal pre-Kata state (the factory poller
		// retries every 2s, a dest meta-write has no persist to enrich):
		// stay quiet there. Any other failure (permission, not-a-directory)
		// means VMConfig enrichment will happen without this sandbox tree,
		// so name the root and cause instead of returning the same nil as
		// "no sandbox yet" with no evidence anywhere.
		if !os.IsNotExist(err) {
			slog.Warn("Failed to scan Kata sandbox root; skipping persist.json lookup", "root", root, "error", err)
		}
		return nil
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(root, e.Name(), "persist.json")
		raw, err := ReadPersist(path)
		if err != nil {
			// A sandbox that has not persisted yet is expected; any other
			// read failure means this sandbox's VMConfig is skipped, so
			// surface it like the parse failure on the next line.
			if !os.IsNotExist(err) {
				slog.Warn("Failed to read Kata persist.json; skipping", "path", path, "error", err)
			}
			continue
		}
		var p SandboxPersist
		if err := json.Unmarshal(raw, &p); err != nil {
			slog.Warn("Failed to parse Kata persist.json; skipping", "path", path, "error", err)
			continue
		}
		p.Path = path
		if fi, serr := os.Stat(path); serr == nil {
			p.Size, p.ModTime = fi.Size(), fi.ModTime()
		}
		return &p
	}
	return nil
}

// MarshalVMConfig builds the JSON blob matching Kata's VMConfig.ToGrpc shape
// from the pieces stored in a sandbox persist.json.
//
// An empty hypervisorConfig is an error, not a blob carrying null: callers
// serve the returned bytes to adopting shims, and a null-config blob is
// non-empty, so it would be served (and, on the factory's startup poller,
// stop it retrying) while carrying no usable VMConfig. A marshal failure
// (only reachable with a hand-built invalid RawMessage: values decoded from
// a persist.json were validated by Unmarshal) is likewise returned instead
// of silently handing callers a nil blob that reads downstream as "no
// config" with no cause logged anywhere.
func MarshalVMConfig(hypervisorType string, hypervisorConfig, agentConfig json.RawMessage) ([]byte, error) {
	if len(hypervisorConfig) == 0 {
		return nil, fmt.Errorf("empty HypervisorConfig for hypervisor type %q", hypervisorType)
	}
	b, err := json.Marshal(map[string]any{
		"HypervisorType":   hypervisorType,
		"HypervisorConfig": hypervisorConfig,
		"AgentConfig":      agentConfig,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal VMConfig (hypervisor type %q): %w", hypervisorType, err)
	}
	return b, nil
}
