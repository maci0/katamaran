// Package hotplug attaches a data disk to a running QEMU over its QMP socket.
//
// It backs the e2e disk-migration path, which needs a data disk to appear in
// the source VM after the VM is already booted. The device is pinned to
// bus=pci-bridge-0,addr=0x8 so the source and destination keep matching PCI
// topology, which live migration requires.
package hotplug

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/clispec"
	"github.com/maci0/katamaran/internal/qmp"
)

// PCI placement for the hot-plugged disk. Fixed rather than configurable:
// a different address on the destination would make the migrated VM's PCI
// topology differ from the source, and migration fails on the mismatch.
const (
	deviceBus  = "pci-bridge-0"
	deviceAddr = "0x8"
)

// QEMU object and device identifiers for the hot-plugged disk.
const (
	diskDriver   = "virtio-blk-pci"
	diskNodeName = "drive-virtio-disk0"
	diskID       = "data-disk0"
	diskFormat   = "raw"
	fileDriver   = "file"
)

func printUsage(w io.Writer) {
	fmt.Fprint(w, `qmp-hotplug-disk: Attach a virtio-blk data disk to a running QEMU over QMP

Usage: qmp-hotplug-disk <qmp-socket> <disk-image>
       qmp-hotplug-disk schema [command]
       qmp-hotplug-disk version

Attaches a virtio-blk data disk to a running QEMU over its QMP socket, so a
booted VM gains a disk without a restart. The disk is pinned to
bus=pci-bridge-0,addr=0x8 to keep PCI topology identical across a live
migration.

Positional arguments:
  <qmp-socket>   Path to the QEMU QMP unix socket
  <disk-image>   Path to the backing image to attach

Exit codes:
  0   Disk attached
  1   Runtime error (QMP socket or attach failure)
  2   Argument error
  130 Interrupted by SIGINT or SIGTERM

Options:
  -o, --output FMT   Output format: auto, text, or json [default: auto]; also -oFMT and --output=FMT. auto stays text on a pipe
  -v, --version      Show version and exit
  -h, --help         Show this help and exit
`)
}

func specDoc() clispec.Doc {
	return clispec.New("qmp-hotplug-disk", buildinfo.Version, "Attach a virtio-blk data disk to a running QEMU over QMP.", []clispec.Command{{
		Name:        "attach",
		Bare:        true,
		Description: "Attach a disk. Invoked as qmp-hotplug-disk <qmp-socket> <disk-image>; the word attach is accepted as a no-op prefix. Idempotent: a rerun with the same socket and image converges on the already-attached disk.",
		Effects:     "idempotent",
		OutputKind:  "opaque",
		MediaType:   "text/plain",
	}}, clispec.ErrorsWithSignal())
}

// gateDoc is specDoc plus the value-flag names derived from a FlagSet
// mirroring the flags the binary parses, so Gate's --output scan never
// mistakes a flag value for the output flag.
func gateDoc() clispec.Doc {
	fs := flag.NewFlagSet("qmp-hotplug-disk", flag.ContinueOnError)
	fs.Bool("help", false, "")
	fs.Bool("h", false, "")
	fs.Bool("version", false, "")
	fs.Bool("v", false, "")
	doc := specDoc()
	doc.ValueFlags = clispec.ValueFlags(fs)
	return doc
}

// Run contains all CLI logic: flag parsing, validation, and the QMP
// conversation. Extracted from main() so the argument handling is testable
// without os.Exit.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	mode, rest, code, handled := clispec.Gate(args, stdout, stderr, "qmp-hotplug-disk", buildinfo.Version, gateDoc(), printUsage)
	if !handled {
		code = run(ctx, rest, stdout, stderr, mode)
	}
	clispec.Finish(stderr, mode, code)
	return code
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, mode string) int {
	fs := flag.NewFlagSet("qmp-hotplug-disk", flag.ContinueOnError)
	fs.SetOutput(stderr)

	helpFlag := fs.Bool("help", false, "")
	helpFlagShort := fs.Bool("h", false, "")
	versionFlag := fs.Bool("version", false, "")
	versionShort := fs.Bool("v", false, "")

	fs.Usage = func() { printUsage(stderr) }

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if *helpFlag || *helpFlagShort {
		if fs.NArg() > 0 {
			fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n\n", strings.Join(fs.Args(), " "))
			printUsage(stderr)
			return 2
		}
		printUsage(stdout)
		return 0
	}
	if *versionFlag || *versionShort {
		if fs.NArg() > 0 {
			fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n\n", strings.Join(fs.Args(), " "))
			printUsage(stderr)
			return 2
		}
		if err := buildinfo.WriteVersion(stdout, mode, "qmp-hotplug-disk", buildinfo.Version); err != nil {
			fmt.Fprintf(stderr, "Error: write version: %v\n", err)
			return 1
		}
		return 0
	}

	if fs.NArg() != 2 {
		fmt.Fprintf(stderr, "Error: expected 2 arguments, got %d\n\n", fs.NArg())
		printUsage(stderr)
		return 2
	}

	if err := attach(ctx, fs.Arg(0), fs.Arg(1)); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		if ctx.Err() != nil {
			return 130
		}
		return 1
	}
	return 0
}

// attach adds the block backend and then the frontend device. The two must
// land in this order: device_add references the node-name that blockdev-add
// defines, and QEMU rejects a device whose drive does not exist yet.
//
// Attach is idempotent: a rerun (e2e retry after a lost response, operator
// double-run) must converge instead of failing on QEMU's duplicate
// node-name/device-id rejection. query-blockdev tells us whether this
// exact backend (same node-name, same backing file) already exists; when
// it does, blockdev-add is skipped and only device_add runs, and a
// duplicate-id device_add error is treated as success because the device
// is already attached with the pinned PCI placement this tool always uses.
func attach(ctx context.Context, socketPath, diskImage string) error {
	client, err := qmp.NewClient(ctx, socketPath)
	if err != nil {
		return err
	}
	defer client.Close()

	hasBackend, err := hasBlockdev(ctx, client, diskNodeName, diskImage)
	if err != nil {
		return err
	}
	if !hasBackend {
		if _, err = client.Execute(ctx, "blockdev-add", qmp.BlockdevAddArgs{
			Driver:   diskFormat,
			NodeName: diskNodeName,
			File: qmp.BlockdevFileSpec{
				Driver:   fileDriver,
				Filename: diskImage,
			},
		}); err != nil {
			// Lost-response race with the pre-check above: another
			// attach (or this tool's own first attempt whose reply
			// was lost) created the backend between query-blockdev
			// and blockdev-add. The backend now exists under our
			// exact node-name for this image, which is the desired
			// end state — verify that, do not fail the attach.
			if exists, qerr := hasBlockdev(ctx, client, diskNodeName, diskImage); qerr == nil && exists {
				slog.Info("blockdev-add raced a concurrent attach; backend already present, converging", "node_name", diskNodeName, "file", diskImage)
			} else {
				return fmt.Errorf("blockdev-add: %w", err)
			}
		}
	}

	if _, err = client.Execute(ctx, "device_add", qmp.DeviceAddArgs{
		Driver: diskDriver,
		Drive:  diskNodeName,
		ID:     diskID,
		Bus:    deviceBus,
		Addr:   deviceAddr,
	}); err != nil {
		if isDuplicateDevice(err) {
			return nil
		}
		return fmt.Errorf("device_add: %w", err)
	}

	return nil
}

// hasBlockdev reports whether QEMU already has a block backend named
// nodeName backed by file. A backend under the same name but a different
// file is not this attach — proceeding would silently reuse the wrong
// disk, so it reports false and the caller's blockdev-add surfaces QEMU's
// duplicate-name error instead.
func hasBlockdev(ctx context.Context, client *qmp.Client, nodeName, file string) (bool, error) {
	raw, err := client.Execute(ctx, "query-blockdev", nil)
	if err != nil {
		return false, fmt.Errorf("query-blockdev: %w", err)
	}
	var infos []qmp.BlockdevInfo
	if err := json.Unmarshal(raw, &infos); err != nil {
		return false, fmt.Errorf("decode query-blockdev response: %w", err)
	}
	for _, info := range infos {
		if info.NodeName == nodeName && info.File == file {
			return true, nil
		}
	}
	return false, nil
}

// isDuplicateDevice reports whether a device_add failure is QEMU rejecting
// an already-present device id. QMP errors arrive as *qmp.Error wrapped by
// Execute; matching on the message keeps this tool independent of QEMU's
// exact error class for the duplicate case.
func isDuplicateDevice(err error) bool {
	var qerr *qmp.Error
	if errors.As(err, &qerr) && strings.Contains(qerr.Desc, "already") {
		return true
	}
	return strings.Contains(err.Error(), "device_add") && strings.Contains(err.Error(), diskID) && strings.Contains(err.Error(), "already")
}
