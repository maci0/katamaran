// Package buildinfo provides shared build metadata for katamaran binaries.
package buildinfo

import (
	"encoding/json"
	"fmt"
	"io"
)

// Version is the release version, shared across all katamaran binaries to
// prevent drift during releases. Override at build time via ldflags:
//
//	go build -ldflags "-X github.com/maci0/katamaran/internal/buildinfo.Version=v1.0.0"
var Version = "v0.9.0"

// WriteVersion writes the version line in text mode or a JSON object in
// json mode. encoding/json, not %q: %q Go escapes are not valid JSON for
// control/invalid/non-ASCII versions.
func WriteVersion(w io.Writer, mode, name, version string) {
	if mode == "json" {
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(map[string]string{"version": version})
		return
	}
	fmt.Fprintf(w, "%s %s\n", name, version)
}
