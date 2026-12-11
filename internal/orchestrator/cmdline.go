package orchestrator

import (
	"fmt"
	"github.com/maci0/katamaran/internal/migcontract"
	"path/filepath"
)

// cmdlinePathFor returns the per-migration cmdline file path inside
// migcontract.CmdlineHostDir. Used by Apply to build the source binary's
// --emit-cmdline-to flag. The dest binary materializes pod-log-fetched
// cmdlines under the same directory (migcontract.CmdlineHostDir), so both
// sides must agree on it.
func cmdlinePathFor(id MigrationID) string {
	return filepath.Join(migcontract.CmdlineHostDir, fmt.Sprintf("cmdline-%s.txt", id))
}
