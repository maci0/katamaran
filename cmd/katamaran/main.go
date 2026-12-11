// Command katamaran runs the node-local source and destination migration CLI.
// The command stays intentionally thin and delegates CLI behavior to
// internal/nodecli so validation and dispatch remain testable.
package main

import (
	"os"

	"github.com/maci0/katamaran/internal/nodecli"
	"github.com/maci0/katamaran/internal/signalctx"
)

func main() {
	ctx, stop := signalctx.Notify()
	defer stop()
	os.Exit(nodecli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}
