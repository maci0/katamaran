package migration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/maci0/katamaran/internal/adopt"
	"github.com/maci0/katamaran/internal/logging"
)

// Defaults for cmdline replay. Var-not-const so tests can swap them.
var (
	// destReplayDefaultSandbox is the sandbox identifier used for the synthetic
	// dest VM directory under /run/vc/vm/<id>/ when DestConfig.SandboxID is
	// empty. The directory must already match the QMPSocket parent so that
	// the existing dest QMP-connect path picks up the spawned QEMU's monitor.
	// Defaults to adopt.DefaultSandboxID, the id the controller stamps on
	// adoption Pods and the shim falls back to.
	destReplayDefaultSandbox = adopt.DefaultSandboxID

	// kataSharedSandboxRoot is where Kata stages per-sandbox virtiofs shared
	// directories. virtiofsd is started with --shared-dir under this root.
	// Test seam: tests replace it with a writable temp dir to avoid needing
	// root for the production /run path.
	kataSharedSandboxRoot = "/run/kata-containers/shared/sandboxes"

	// destReplayVirtiofsd is the virtiofsd binary path Kata installs.
	destReplayVirtiofsd = "/opt/kata/libexec/virtiofsd"
)

var (
	// nvdimmTempDir is where the replayed nvdimm image copy is staged before
	// it is handed to QEMU. Empty means os.TempDir() (TMPDIR, else /tmp on
	// Unix): the dest container must reach it, so job templates pin TMPDIR
	// to a node-shared path rather than a pod-private dir. Test seam: tests
	// point it at their own temp dir, which keeps the leaked-file check off
	// the shared temp namespace that concurrent tests write to.
	nvdimmTempDir = ""

	// destReplaySocketWaitTotal bounds how long we wait for the QEMU QMP
	// socket to appear after spawning QEMU.
	destReplaySocketWaitTotal = 15 * time.Second

	// destReplaySocketPollInterval is the polling cadence for the QMP socket.
	destReplaySocketPollInterval = 1 * time.Second

	// destReplayVirtiofsdSocketWait is how long startVirtiofsd waits for the
	// spawned virtiofsd to bind its UNIX socket before QEMU tries to use it.
	destReplayVirtiofsdSocketWait = 5 * time.Second

	// destReplaySleep is the fixed wait the source uses (in replay mode) for
	// the dest QEMU to be up, instead of TCP-probing. See source.go for why
	// the probe is incompatible with QEMU's migration peek. Sized to cover:
	// dest pod scheduling + image pull + virtiofsd start + QEMU spawn +
	// QMP set-capabilities + migrate-incoming open. Empirically ~10-15s on
	// a warm cluster, stretching to 30-40s on a freshly added dest node
	// (cgroup setup, image fetch, kata-deploy wiring).
	destReplaySleep = 60 * time.Second
)

// destReplayQEMUBinary returns the QEMU binary path used to spawn the
// destination QEMU when DestConfig.QEMUBinary is empty. The captured
// cmdline's argv[0] is intentionally NOT used: a compromised source pod
// could write an arbitrary path there and exec a non-QEMU binary on the
// dest node (see spawnReplayedQEMU).
//
// kata-deploy installs the arch-specific QEMU binary under /opt/kata/bin:
// qemu-system-x86_64 on amd64 hosts, qemu-system-aarch64 on arm64 hosts.
// Both are release targets (see .github/workflows/release.yml), so pick by
// runtime.GOARCH instead of hardcoding one. Any other GOARCH is an error:
// silently exec'ing the x86_64 binary on it would fail deep inside
// spawnDetachedProcess with a misleading exec-format error. Callers with an
// explicit cfg.QEMUBinary override never need the default and must not
// fail on arch grounds (see spawnReplayedQEMU).
func destReplayQEMUBinary() (string, error) {
	switch runtime.GOARCH {
	case "arm64":
		return "/opt/kata/bin/qemu-system-aarch64", nil
	case "amd64":
		return "/opt/kata/bin/qemu-system-x86_64", nil
	default:
		return "", fmt.Errorf("unsupported GOARCH %q for cmdline replay: want amd64 or arm64 (set QEMUBinary explicitly)", runtime.GOARCH)
	}
}

// memPathRegex matches `mem-path=<path>` clauses inside a memory-backend-file
// argument. Used to locate the nvdimm image path in the captured source cmdline.
// We reject any match where the path lives under /dev/shm because that's the
// guest RAM backing file (also a memory-backend-file), not the nvdimm image.
var memPathRegex = regexp.MustCompile(`mem-path=([^,]+)`)

// nvdimmPathAllowedPrefixes constrains the source-supplied nvdimm image path
// to roots where Kata stages its rootfs images. The captured cmdline travels
// from a source pod we may not fully trust (a compromised source could craft
// an arbitrary path here); without this allowlist the dest would copy any
// node-local file the dest pod can read into the migrated guest's nvdimm,
// turning the replay channel into an arbitrary-file-read primitive on the
// dest node. Paths outside these prefixes (or containing ".." traversal) are
// dropped: the caller falls back to replay without an nvdimm copy.
var nvdimmPathAllowedPrefixes = []string{
	"/opt/kata/",
	"/usr/share/kata-containers/",
	"/var/lib/kata/",
	"/run/kata-containers/",
}

// capturedPathAllowedPrefixes constrains every other host path in the
// captured cmdline (-drive file=, socket chardev path=, mem-path=) to the
// Kata image roots plus the sandbox root. Without it a captured
// `-drive file=/etc/shadow` or `-chardev socket,path=/tmp/evil.sock`
// makes the privileged dest QEMU open/write/bind a source-chosen host
// path. Derived from nvdimmPathAllowedPrefixes so the shared roots have
// one definition. Guest RAM under /dev/shm is the one exception
// (mem-path only): Kata backs RAM there and dropping it breaks every
// real replay.
var capturedPathAllowedPrefixes = append(append([]string{}, nvdimmPathAllowedPrefixes...), "/run/vc/vm/")

func isAllowedCapturedPath(p string) bool {
	if p == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return false
	}
	roots := append([]string{}, capturedPathAllowedPrefixes...)
	if sandboxRoot != "" {
		roots = append(roots, sandboxRoot)
	}
	for _, pref := range roots {
		if strings.HasPrefix(p, pref) || hasPathPrefix(p, pref) {
			return resolvedWithinRoot(p, pref)
		}
	}
	return false
}

func isAllowedRAMPath(p string) bool {
	return hasPathPrefix(p, "/dev/shm") && filepath.Clean(p) == p && resolvedWithinRoot(p, "/dev/shm")
}

// resolvedWithinRoot reports whether p, after resolving symlinks in its
// existing ancestors, still lives under root (itself resolved the same
// way). A lexical allowlist alone is bypassable by a symlink planted
// under an allowed root pointing outside it (e.g. /opt/kata/link ->
// /etc, then file=/opt/kata/link/shadow). Nonexistent leaves resolve
// through their existing ancestor; only those existing ancestors'
// targets are checked, matching what QEMU's open(2) would traverse.
func resolvedWithinRoot(p, root string) bool {
	resolvedP, err := resolveExistingPrefix(p)
	if err != nil {
		return false
	}
	resolvedRoot, err := resolveExistingPrefix(root)
	if err != nil {
		resolvedRoot = filepath.Clean(root)
	}
	return hasPathPrefix(resolvedP, resolvedRoot)
}

func resolveExistingPrefix(p string) (string, error) {
	p = filepath.Clean(p)
	var rest []string
	cur := p
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, rest[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) && cur == p {
			// The path itself exists but cannot be resolved (loop,
			// dangling link target): fail closed.
			if _, lerr := os.Lstat(cur); lerr == nil {
				return "", err
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p), nil
		}
		rest = append(rest, filepath.Base(cur))
		cur = parent
	}
}

// hasPathPrefix reports whether p equals prefix or lives under it
// (prefix + separator). It is the boundary-safe form of a string prefix
// test: "/dev/shmfoo" must not match the "/dev/shm" root, and a root of
// "/" must not collapse to "//" the way TrimRight(root, "/")+"/" does.
func hasPathPrefix(p, prefix string) bool {
	clean := filepath.Clean(prefix)
	if p == clean {
		return true
	}
	// Root "/" already ends in the separator; appending another would
	// collapse to "//" and never match.
	if clean == string(filepath.Separator) {
		clean = ""
	}
	return strings.HasPrefix(p, clean+string(filepath.Separator))
}

// sanitizeCapturedOptValue drops path-bearing key=value pairs (file=,
// filename=, path=, socket=, mem-path=) whose host path is outside the
// allowlist and forces tap script=/downscript= off (QEMU execs them as shell).
func sanitizeCapturedOptValue(v string, rw cmdlineRewrite) string {
	if !strings.Contains(v, "=") {
		return v
	}
	parts := strings.Split(v, ",")
	out := parts[:0]
	for _, part := range parts {
		key, val, hasEq := strings.Cut(part, "=")
		if !hasEq {
			out = append(out, part)
			continue
		}
		// QEMU option names are byte-exact ASCII; fold ASCII only so a
		// non-ASCII key spelling (dotted İ, Kelvin sign) cannot fold
		// into script=/file= here while QEMU ignores it as inert.
		lower := logging.AsciiLower(strings.TrimSpace(key))
		// Dotted sub-options (audiodev out.filename=/in.filename=) carry a
		// host path under a compound key QEMU parses separately.
		if strings.HasSuffix(lower, ".filename") || strings.HasSuffix(lower, ".path") {
			lower = "filename"
		}
		switch lower {
		case "driver":
			// -blockdev driver=host_device,filename=/dev/... opens a raw
			// host device even when filename= is dropped as unallowlisted
			// only if it survives; dropping the driver part makes a
			// driverless -blockdev fail closed in QEMU.
			if v := logging.AsciiLower(val); v == "host_device" || v == "host_cdrom" || v == "host_floppy" {
				slog.Warn("Dropped host-device block driver from captured cmdline", "value", val)
			} else {
				out = append(out, part)
			}
		case "listen":
			// Socket netdev/chardev listen= binds a capture-chosen
			// network listener on the dest host. Dropping the key
			// leaves the backend unconfigured and QEMU fails closed.
			slog.Warn("Dropped listen= from captured cmdline", "value", val)
		case "fd", "fds", "vhostfd", "vhostfds":
			// Inherited-fd transports (kata-shim hands QMP/vsock/tap fds
			// via SCM_RIGHTS) have no replay analog on the dest node:
			// those fds do not exist in the spawned QEMU. Drop silently,
			// like stripFDKeys, which already covers -netdev/-device;
			// centralizing here covers -chardev and bare tokens too.
		case "script", "downscript":
			out = append(out, lower+"=no")
		case "file", "filename", "path", "socket", "socket-path", "logfile", "gurestrict", "gucmdpath", "image", "snapshotfile", "pathname", "parameters-file", "boot-file", "romfile":
			if isAllowedCapturedPath(val) || (rw.dstSandboxDir != "" && hasPathPrefix(val, rw.dstSandboxDir)) {
				out = append(out, part)
			} else {
				slog.Warn("Dropped unsafe host path from captured cmdline", "key", lower, "value", val)
			}
		case "mem-path":
			if isAllowedRAMPath(val) || isAllowedCapturedPath(val) || (rw.dstNvdimmPath != "" && val == rw.dstNvdimmPath) {
				out = append(out, part)
			} else {
				slog.Warn("Dropped unsafe mem-path from captured cmdline", "value", val)
			}
		default:
			out = append(out, part)
		}
	}
	return strings.Join(out, ",")
}

// readonlyRegex strips `readonly=on` and `readonly=true` clauses from a
// device argument, with or without a leading comma. The source uses
// readonly=on for the nvdimm image; the destination must accept writes
// during migration so QEMU can apply the transferred nvdimm pages.
var readonlyRegex = regexp.MustCompile(`(?:^readonly=(?:on|true)|,readonly=(?:on|true))`)

// substituteCapturedPaths rewrites a token's sandbox/nvdimm paths from
// source to destination spellings plus the sandbox-id key, then strips a
// readonly= key. It is the one substitution sequence every cmdline case
// shares (chardev, drive/object, pflash/blockdev, the fallthrough belt,
// and the belt's value token): hand copies drifted in exactly which
// substitutions each applied, so this helper is now the single definition.
// Empty source spellings are skipped (the guards the copies carried).
func substituteCapturedPaths(v string, rw cmdlineRewrite, srcSandboxKey, dstSandboxKey string) string {
	if rw.srcSandboxDir != "" && rw.dstSandboxDir != "" {
		v = strings.ReplaceAll(v, rw.srcSandboxDir, rw.dstSandboxDir)
	}
	if srcSandboxKey != "" && strings.Contains(v, srcSandboxKey) {
		v = strings.ReplaceAll(v, srcSandboxKey, dstSandboxKey)
	}
	if rw.srcNvdimmPath != "" && rw.dstNvdimmPath != "" {
		v = strings.ReplaceAll(v, rw.srcNvdimmPath, rw.dstNvdimmPath)
	}
	if strings.Contains(v, "readonly=") {
		v = readonlyRegex.ReplaceAllString(v, "")
	}
	return v
}

// extractNvdimmPath finds the nvdimm image path in the captured cmdline.
// It returns the first mem-path= value that is not under /dev/shm and that
// lives under a known Kata image root (see nvdimmPathAllowedPrefixes).
// Returns the empty string if no safe candidate is found (in which case the
// caller skips the writable-copy step).
func extractNvdimmPath(args []string) string {
	for _, a := range args {
		if !strings.Contains(a, "mem-path=") {
			continue
		}
		for _, m := range memPathRegex.FindAllStringSubmatch(a, -1) {
			p := m[1]
			if hasPathPrefix(p, "/dev/shm") {
				continue
			}
			if !isAllowedNvdimmPath(p) {
				slog.Warn("Rejected nvdimm mem-path outside allowed Kata roots; skipping writable-copy",
					"mem_path", p, "allowed_prefixes", nvdimmPathAllowedPrefixes)
				continue
			}
			return p
		}
	}
	return ""
}

// isAllowedNvdimmPath enforces that a captured nvdimm image path is absolute,
// has no ".." traversal, and lives under one of the prefixes Kata uses for
// rootfs images. Mirrors isAllowedCapturedPath: boundary-safe prefix
// (hasPathPrefix, so "/var/lib/kata-evil/…" cannot borrow "/var/lib/kata/")
// plus resolvedWithinRoot, so a symlink planted under an allowed root
// pointing outside it is refused. openNoFollow in copyNvdimmImage only
// refuses a symlink final component; an intermediate symlink would
// otherwise still traverse to an arbitrary host file.
func isAllowedNvdimmPath(p string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	if filepath.Clean(p) != p {
		return false
	}
	for _, pref := range nvdimmPathAllowedPrefixes {
		if hasPathPrefix(p, pref) {
			return resolvedWithinRoot(p, pref)
		}
	}
	return false
}

// cmdlineRewrite groups the substitution pairs transformCmdline applies to
// the captured argv. Six positional string parameters could be swapped
// silently at the call site; named fields make each pair's direction
// explicit.
type cmdlineRewrite struct {
	// srcSandboxDir → dstSandboxDir remaps the /run/vc/vm/<uuid>/ prefixes.
	srcSandboxDir string
	dstSandboxDir string
	// srcSandboxID → dstSandboxID remaps sandbox-<id> path segments
	// (kata-agent / virtiofs share-dir paths).
	srcSandboxID string
	dstSandboxID string
	// srcNvdimmPath → dstNvdimmPath repoints the nvdimm backend at the
	// writable copy made on dest.
	srcNvdimmPath string
	dstNvdimmPath string
	// tapIface is injected into a tap -netdev when the captured cmdline lost
	// its ifname= key with the kata-shim's inherited fd. Must match the
	// interface spawnReplayedQEMU pre-creates and the qdisc RunDestination
	// installs, or the zero-drop buffering silently targets the wrong device.
	tapIface string
}

// canonicalCapturedOption returns the QEMU option name a captured token
// selects, in the single-dash spelling the transform switch matches, plus
// any glued value ("" when the token is exactly the option). QEMU parses
// "--opt", "-opt", and "-opt=value" identically, accepts unambiguous
// abbreviations of long options ("-char" for "-chardev"), and reads a value
// glued to the option name with no separator ("-chardevfile,..."). The
// capture is untrusted: matching only the kata-shim's exact "-opt value"
// spelling lets "--qmp unix:...", "-incoming=migrate" or
// "-plugin=/tmp/evil.so" sail past the deny/repin rules below into the
// privileged dest QEMU. Canonicalizing here closes that spelling class;
// an abbreviation that matches several known options is not canonicalized
// (QEMU itself rejects ambiguous prefixes) and the caller drops the
// ambiguous token instead of guessing.
func canonicalCapturedOption(token string) (name, glued string, isOpt bool) {
	if len(token) < 2 || token[0] != '-' {
		return "", "", false
	}
	body := strings.TrimPrefix(token[1:], "-")
	if body == "" {
		return "", "", false
	}
	cand, val, hasVal := strings.Cut(body, "=")
	if !hasVal {
		cand, val = body, ""
		for _, known := range capturedOptionNames {
			if known == cand {
				return "-" + known, "", true
			}
		}
		// Glued form: "-chardevfile,path=..." — the longest known option
		// that prefixes the token. Longest-match wins so an exact longer
		// option listed above (already returned) is never shadowed, and
		// an unlisted longer option still resolves to its known prefix
		// rather than falling through verbatim.
		best := ""
		for _, known := range capturedOptionNames {
			if strings.HasPrefix(cand, known) && len(cand) > len(known) && len(known) > len(best) {
				best = known
			}
		}
		if best != "" {
			return "-" + best, cand[len(best):], true
		}
		// Abbreviated long option: unique prefix of a known option.
		match := ""
		for _, known := range capturedOptionNames {
			if strings.HasPrefix(known, cand) {
				if match != "" {
					return "", "", true // ambiguous: caller drops
				}
				match = known
			}
		}
		if match != "" {
			return "-" + match, "", true
		}
		return "-" + cand, "", true
	}
	// "-opt=value": resolve cand against known names (exact, then unique
	// prefix, then glued-prefix for "-chardevfile=..." shapes). A unique
	// prefix match is an abbreviation: QEMU reads "-char=dev" as the
	// option "-chardev" whose value is the NEXT token ("dev" is part of
	// the option name, not the value — the capture wrote "-char=dev"
	// meaning "-chardev <next>"). Returning val="dev" as glued would
	// splice "dev" in as the value and strand the real value as a bare
	// positional, so report no glued value for prefix matches and let
	// the separate-token consumption take the next token.
	for _, known := range capturedOptionNames {
		if known == cand {
			return "-" + known, val, true
		}
	}
	match := ""
	for _, known := range capturedOptionNames {
		if strings.HasPrefix(known, cand) {
			if match != "" {
				return "", "", true
			}
			match = known
		}
	}
	if match != "" {
		return "-" + match, "", true
	}
	best := ""
	for _, known := range capturedOptionNames {
		if strings.HasPrefix(cand, known) && len(cand) > len(known) && len(known) > len(best) {
			best = known
		}
	}
	if best != "" {
		return "-" + best, cand[len(best):] + "=" + val, true
	}
	return "-" + cand, val, true
}

// capturedOptionNames is every option name the transform switch or deny
// list matches, plus common value-taking QEMU options whose glued and
// abbreviated spellings must canonicalize so their values are consumed
// (not mistaken for positionals). Prefix matching needs the full set:
// abbreviating "-char" is only safe once every "-char*" option is listed.
var capturedOptionNames = []string{
	"daemonize", "incoming", "qmp", "qmp-pretty", "monitor", "netdev", "nic",
	"device", "chardev", "drive", "object", "fsdev", "virtfs", "kernel",
	"initrd", "dtb", "bios", "fw_cfg", "append", "pidfile", "D", "trace",
	"vnc", "display", "gdb", "s", "plugin", "spice", "semihosting-config",
	"hda", "hdb", "hdc", "hdd", "vda", "vdb", "vdc", "vdd", "sda", "sdb",
	"sdc", "sdd", "fda", "fdb", "cdrom", "pflash", "blockdev", "serial",
	"parallel", "tpmdev", "option-rom", "rom", "openfirmware", "prom-env",
	"ia64-firmware", "audiodev", "tftp", "ftp", "smb", "semihosting",
	"loadvm", "d", "osk", "S", "nographic", "snapshot", "audio", "net",
	"chardev-preload",
	"machine", "cpu", "m", "smp", "name", "boot", "nodefaults", "no-reboot",
	"no-shutdown", "rtc", "global", "set", "runstate", "action", "watchdog",
	"sandbox", "r", "icount", "overcommit", "trace-file", "debugcon",
	"semihosting-cmdline", "semihosting-arg", "smbios", "numa", "realtime",
	"migration", "balloon", "accel",
}

// valueTakingCapturedOption reports whether the canonical option consumes
// the following token as its value in the separate-token spelling. Used to
// keep an unknown-but-recognized option's value paired after
// canonicalization: without it "-machine accel=kvm" would emit the value
// as a bare positional. Options the switch consumes itself never reach
// the fallthrough, so they need no entry here beyond the deny lists.
func valueTakingCapturedOption(name string) bool {
	switch name {
	case "-machine", "-cpu", "-m", "-smp", "-name", "-boot", "-rtc",
		"-global", "-set", "-runstate", "-action", "-watchdog", "-sandbox",
		"-icount", "-overcommit", "-trace-file", "-debugcon",
		"-semihosting-cmdline", "-semihosting-arg", "-smbios", "-numa",
		"-realtime", "-migration", "-balloon":
		return true
	}
	return false
}

// isKnownCapturedOption reports whether the canonical name is a QEMU
// option this transform explicitly handles or denies. Unknown options
// keep their original spelling so an unrecognized "-foo=bar" token is
// sanitized by the belt below instead of being silently respelled.
func isKnownCapturedOption(name string) bool {
	for _, known := range capturedOptionNames {
		if "-"+known == name {
			return true
		}
	}
	return false
}

// isNoArgCapturedOption reports whether the canonical option takes no
// value, so a glued "=value" on it must be discarded rather than spliced
// in as a stray positional.
func isNoArgCapturedOption(name string) bool {
	switch name {
	case "-S", "-nographic", "-snapshot", "-daemonize", "-qmp-pretty",
		"-no-reboot", "-no-shutdown", "-nodefaults", "-no-user-config",
		"-mem-prealloc":
		return true
	}
	return false
}

// transformCmdline rewrites a captured source QEMU cmdline so it can run on
// the destination node with -incoming defer.
//
// args is the full /proc/<src_qemu>/cmdline split on NUL. The first element
// is argv[0] (the QEMU binary itself) and is consumed as the spawn target.
//
// Substitutions performed:
//   - rw.srcSandboxDir → rw.dstSandboxDir (typically /run/vc/vm/<src> → /run/vc/vm/<dst>)
//   - sandbox-<rw.srcSandboxID> → sandbox-<rw.dstSandboxID> (kata-agent / virtiofs share-dir paths)
//   - rw.srcNvdimmPath → rw.dstNvdimmPath (writable copy)
//   - strip ,readonly=on / ,readonly=true on the nvdimm backend
//   - drop existing -daemonize and -incoming <arg>
//   - drop -monitor <arg> and -pidfile, drop a -chardev file backend, and
//     repin every -qmp socket to the dest sandbox dir
//   - append -incoming defer (QEMU runs in the foreground; see body for why)
//
// The returned slice is the QEMU argv without argv[0], which is returned
// separately and is not safe to exec: spawnReplayedQEMU resolves the binary
// from the trusted install path instead. Returns an error only if args is
// empty.
func transformCmdline(args []string, rw cmdlineRewrite) (binary string, qemuArgs []string, err error) {
	if len(args) == 0 {
		return "", nil, errors.New("empty cmdline (no argv[0])")
	}
	binary = args[0]

	out := make([]string, 0, len(args)-1)
	// Pre-compose the sandbox-id replacement keys once; transformCmdline runs
	// against potentially hundreds of argv entries.
	var srcSandboxKey, dstSandboxKey string
	if rw.srcSandboxID != "" && rw.dstSandboxID != "" {
		srcSandboxKey = "sandbox-" + rw.srcSandboxID
		dstSandboxKey = "sandbox-" + rw.dstSandboxID
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		// QEMU's option parser accepts a leading "--" as an alias for "-"
		// (getopt_long style: --drive ≡ -drive, --qmp ≡ -qmp, --plugin ≡
		// -plugin). The exact-match switch below keys on the single-dash
		// spelling, so a captured "--qmp tcp:..." / "--monitor ..." /
		// "--incoming ..." / "--vnc ..." / "--plugin ..." would fall
		// through unsanitized and re-bind a capture-chosen endpoint (or
		// load a host library) on the dest host. Fold "--name" to "-name"
		// at loop entry: emitted argv then carries only the spelling the
		// switch vetted. A bare "--" (end-of-options marker, no name)
		// passes through untouched. Keep this unconditional fold ahead of
		// canonicalization below: canonicalCapturedOption leaves unknown
		// options ("--foo=bar") verbatim, so folding here is what emits
		// them under the single-dash spelling the belt vetted.
		if opt, ok := strings.CutPrefix(a, "--"); ok && opt != "" {
			a = "-" + opt
		}
		// Canonicalize the option spelling before any matching: QEMU also
		// accepts "--opt", "-opt=value", unambiguous abbreviations, and
		// "-opt<value>" glued forms, none of which the exact-token switch
		// below would recognize. A glued value is spliced in as the next
		// token (consumed by the same case that consumes a separate
		// value), so every deny/repin rule applies regardless of
		// spelling. An ambiguous abbreviation (name == "") is dropped:
		// QEMU rejects it too, and guessing could pick the wrong option.
		optName := a
		if canon, g, isOpt := canonicalCapturedOption(a); isOpt {
			if canon == "" {
				// Ambiguous abbreviation: QEMU rejects it, but its
				// separate-token value (if any) must not be stranded
				// as a bare positional the belt would keep. Consume
				// the following token as the would-be value too.
				slog.Warn("Dropped captured cmdline token with ambiguous option spelling", "token", a)
				i++
				continue
			}
			optName = canon
			switch {
			case g == "":
				// Bare canonical spelling ("--opt" / "-abbr"): emit the
				// canonical name; a separate value token, if any, is
				// consumed by the matching case exactly as before.
				a = optName
			case isNoArgCapturedOption(optName):
				// "-snapshot=foo" style: QEMU rejects a value on a
				// no-arg flag, and the deny rules drop the flag
				// anyway. Discard the glued value instead of splicing
				// it in as a bare positional.
				a = optName
			case !isKnownCapturedOption(optName):
				// Unknown option with a glued value ("-foo=bar"):
				// keep the token verbatim; the belt below sanitizes
				// its key=value pairs like any fallthrough token.
			default:
				// Known value-taking option: splice the glued value
				// in as the next token so the matching case consumes
				// it via its i+1 logic, exactly like the separate
				// spelling. The inner append copies first, so
				// overwriting args[i+1:] in the outer append is safe.
				args = append(args[:i+1], append([]string{g}, args[i+1:]...)...)
				a = optName
			}
		}
		switch a {
		case "-daemonize":
			continue
		case "-incoming":
			// -incoming takes one positional argument (e.g. tcp:[::]:4444).
			// Early-exit forms (migrate, exec, fd:N, "defer" within a
			// semicolon list) terminate or hand off the replayed QEMU;
			// deferring again cannot override a captured migrate/exec.
			if i+1 < len(args) {
				for _, term := range strings.Split(args[i+1], ";") {
					t := strings.TrimSpace(term)
					if t == "migrate" || strings.HasPrefix(t, "exec:") || strings.HasPrefix(t, "fd:") {
						slog.Warn("Dropped captured -incoming activation term", "arg", t)
						break
					}
				}
			}
			i++
			continue
		case "-qmp":
			// -qmp may be specified multiple times. The kata-shim passes its
			// primary QMP via inherited fd=N (e.g. `unix:fd=3,server=on`),
			// which has no replay analog because the receiving fork-exec
			// chain doesn't carry that fd. The "extra" socket bound to
			// path=... is the one we want to keep, repinned to the dest
			// sandbox dir so the capture cannot place the monitor on a
			// host path of its choosing. Any non-unix transport (tcp:,
			// vsock:) would bind a network listener on the dest host under
			// source control, so drop everything that is not unix:path
			// or unix:<path> after repinning.
			if i+1 < len(args) && strings.Contains(args[i+1], "fd=") {
				i++
				continue
			}
			if i+1 < len(args) {
				if !strings.HasPrefix(args[i+1], qmpUnixPrefix) {
					slog.Warn("Dropped captured -qmp non-unix transport", "arg", args[i+1])
				} else {
					out = append(out, a, pinQMPPath(args[i+1], rw.dstSandboxDir))
				}
				i++
			}
			continue
		case "-monitor":
			// A monitor is full control of the VM (quit, drive writes). With
			// -qmp already present QEMU creates no default one, and the
			// capture's -monitor socket would be a second, unvalidated
			// attacker's-monitor bound at a source-chosen path. Drop it and
			// its one argument.
			i++
			continue
		case "-netdev":
			// Strip fd= keys from the tap netdev (kata-shim passed those
			// via SCM_RIGHTS; we cannot replay them). Add script=no/downscript=no
			// so QEMU doesn't try to run /opt/kata/etc/qemu-ifup. The tap
			// interface itself must exist beforehand: destspawn creates it.
			// A captured script=<path> would otherwise be exec'd by QEMU
			// as root on the dest host; sanitizeCapturedOptValue forces it off.
			if i+1 < len(args) {
				next := sanitizeCapturedOptValue(stripFDKeys(args[i+1]), rw)
				if strings.Contains(next, "readonly=") {
					next = readonlyRegex.ReplaceAllString(next, "")
				}
				// A socket/udp netdev without an allowlisted path= (or fd=,
				// stripped above) would bind a capture-chosen TCP/unix
				// endpoint once host=/port=/listen= are gone only by
				// accident of key pairing; udp uses localaddr/localport,
				// which stripFDKeys never names, so it binds even after
				// the strip. kata-shim emits tap netdevs, so drop every
				// non-tap, non-vhostUser-in-sandbox backend outright.
				if backend, _, _ := strings.Cut(next, ","); backend != "tap" && !strings.HasPrefix(backend, "vhost-user") {
					slog.Warn("Dropped captured non-tap netdev", "value", args[i+1])
					i++
					continue
				}
				if strings.HasPrefix(next, "tap,") || next == "tap" {
					if rw.tapIface != "" && !strings.Contains(next, ",ifname=") {
						next += ",ifname=" + rw.tapIface
					}
					if !strings.Contains(next, ",script=") {
						next += ",script=no"
					}
					if !strings.Contains(next, ",downscript=") {
						next += ",downscript=no"
					}
					// vhost=on without a vhostfd is fine: QEMU opens
					// /dev/vhost-net itself when vhost is requested without
					// an inherited fd.
				}
				out = append(out, a, next)
			}
			i++
			continue
		case "-nic":
			// -nic wraps a netdev backend (tap script= is exec'd by QEMU).
			// Same treatment as -netdev: strip fds, force scripts off,
			// and drop non-tap backends outright (see -netdev).
			if i+1 < len(args) {
				next := sanitizeCapturedOptValue(stripFDKeys(args[i+1]), rw)
				if backend, _, _ := strings.Cut(next, ","); backend != "tap" && !strings.HasPrefix(backend, "vhost-user") {
					slog.Warn("Dropped captured non-tap nic", "value", args[i+1])
					i++
					continue
				}
				out = append(out, a, next)
				i++
			}
			continue
		case "-device":
			// vhost-vsock-pci passes vhostfd=N; drop it so QEMU opens
			// /dev/vhost-vsock itself. vhost-user socket=/path= values
			// outside the sandbox/Kata roots are dropped by sanitize.
			if i+1 < len(args) && isDroppedCapturedDevice(a, args[i+1]) {
				slog.Warn("Dropped captured host-endpoint device from cmdline", "option", a, "value", args[i+1])
				i++
				continue
			}
			if i+1 < len(args) {
				next := sanitizeCapturedOptValue(stripFDKeys(args[i+1]), rw)
				if strings.Contains(next, "readonly=") {
					next = readonlyRegex.ReplaceAllString(next, "")
				}
				// A dropped socket-path= (outside the allowlist) leaves
				// a headless vhost-user device QEMU cannot configure:
				// fail closed at the same place sanitize drops the key
				// instead of emitting a half-configured device.
				if strings.HasPrefix(next, "vhost-user-") && !strings.Contains(next, "socket-path=") && !strings.Contains(next, "chardev=") {
					slog.Warn("Dropped captured vhost-user device without allowlisted socket", "value", args[i+1])
					i++
					continue
				}
				out = append(out, a, next)
			}
			i++
			continue
		case "-chardev":
			// `-chardev file,path=<host path>` makes the privileged dest QEMU
			// truncate and write a host file at a path the capture chooses.
			// kata-shim only ever emits socket-backed chardevs, so dropping the
			// file backend costs a real migration nothing and removes an
			// arbitrary-host-file-write primitive. Socket chardevs are
			// kept only with a sandbox/Kata-root path= (sanitize dot below
			// handles the generic substitution path too).
			if i+1 < len(args) && !isSocketChardev(args[i+1]) {
				slog.Warn("Dropped captured -chardev non-socket backend", "arg", args[i+1])
				i++
				continue
			}
			if i+1 < len(args) {
				v := args[i+1]
				v = substituteCapturedPaths(v, rw, srcSandboxKey, dstSandboxKey)
				v = sanitizeCapturedOptValue(stripFDKeys(v), rw)
				if strings.Contains(v, "readonly=") {
					v = readonlyRegex.ReplaceAllString(v, "")
				}
				// A socket chardev without an allowlisted path= (dropped
				// above, or fd=/host=/port= TCP form) would bind a
				// capture-chosen endpoint or fail confusingly; drop it.
				if !strings.Contains(v, "path=") {
					slog.Warn("Dropped captured -chardev socket without allowlisted path", "arg", args[i+1])
					i++
					continue
				}
				out = append(out, a, v)
				i++
				continue
			}
		case "-drive", "-object", "-fsdev", "-virtfs":
			// Host-path bearing: -drive file= opens a block device on the
			// dest host, -object mem-path= backs RAM/nvdimm, -fsdev path=
			// shares a host dir. Sanitize after sandbox/nvdimm substitution
			// so the dest sandbox dir and the writable nvdimm copy pass.
			// -object backends naming a capture-chosen host endpoint
			// (secret key file, crypto parameters) are dropped outright:
			// kata-shim emits none of them.
			if i+1 < len(args) && isDroppedCapturedDevice(a, args[i+1]) {
				slog.Warn("Dropped captured host-endpoint object from cmdline", "option", a, "value", args[i+1])
				i++
				continue
			}
			if i+1 < len(args) {
				v := args[i+1]
				v = substituteCapturedPaths(v, rw, srcSandboxKey, dstSandboxKey)
				out = append(out, a, sanitizeCapturedOptValue(v, rw))
				i++
			}
			continue
		case "-kernel", "-initrd", "-dtb", "-bios", "-fw_cfg", "-append":
			// These load host files (or fw_cfg file=/string=) into the
			// guest at privileged QEMU's discretion. Kata's normal QEMU
			// path loads kernel/initrd via -kernel/-initrd from Kata
			// roots on some configs, so keep only allowlisted paths;
			// -append/-fw_cfg string content has no host path and is
			// dropped for fw_cfg file= via sanitize, kept otherwise.
			if i+1 < len(args) {
				v := args[i+1]
				if a == "-fw_cfg" {
					fw := sanitizeCapturedOptValue(v, rw)
					if strings.Contains(fw, "readonly=") {
						fw = readonlyRegex.ReplaceAllString(fw, "")
					}
					out = append(out, a, fw)
				} else if isAllowedCapturedPath(v) {
					out = append(out, a, v)
				} else {
					slog.Warn("Dropped captured host-file option outside Kata roots", "option", a, "value", v)
				}
				i++
			}
			continue
		case "-pidfile":
			// Same class: a capture-chosen host path the root QEMU writes.
			// kata-shim does not pass -pidfile.
			slog.Warn("Dropped captured -pidfile", "arg", a)
			i++
			continue
		case "-D", "-trace", "-vnc", "-display":
			// -D/-trace write a host log file at a capture-chosen path;
			// -vnc/-display bind a capture-chosen network listener (VNC
			// has no auth by default). kata-shim passes none of them.
			slog.Warn("Dropped captured log/display option", "option", a)
			i++
			continue
		case "-gdb":
			// A gdb stub is a second full-control monitor on a
			// capture-chosen transport (tcp:/unix:). Drop it with its arg.
			slog.Warn("Dropped captured -gdb stub", "arg", a)
			i++
			continue
		case "-s":
			// Shorthand for -gdb tcp::1234. No argument.
			slog.Warn("Dropped captured -s gdb shorthand", "arg", a)
			continue
		case "-plugin":
			// -plugin loads a host shared library into the privileged
			// QEMU process: arbitrary code execution as root on dest.
			slog.Warn("Dropped captured -plugin (host library load)", "arg", a)
			i++
			continue
		case "-spice", "-semihosting-config", "-chardev-preload":
			slog.Warn("Dropped captured remote-display/path option", "option", a)
			i++
			continue
		case "-hda", "-hdb", "-hdc", "-hdd", "-vda", "-vdb", "-vdc", "-vdd",
			"-sda", "-sdb", "-sdc", "-sdd", "-fda", "-fdb", "-cdrom":
			// Disk shorthand: next token is a bare host path with no
			// file= key, so sanitizeCapturedOptValue passes it through.
			// Kata never uses shorthands; dropping costs nothing real.
			slog.Warn("Dropped captured disk shorthand", "option", a)
			i++
			continue
		case "-pflash", "-blockdev":
			// Same host-path class as -drive: -pflash file= is a writable
			// firmware image, -blockdev filename= is the file driver
			// backend. Sanitizing (not wholesale dropping) keeps a
			// legitimate Kata firmware/block node whose path survives
			// the allowlist, like -drive.
			if i+1 < len(args) {
				v := args[i+1]
				v = substituteCapturedPaths(v, rw, srcSandboxKey, dstSandboxKey)
				out = append(out, a, sanitizeCapturedOptValue(v, rw))
				i++
			}
			continue
		case "-serial", "-parallel":
			// Direct forms (telnet:host:port, unix:path, file:path, pty)
			// bind/write capture-chosen endpoints. kata-shim always
			// routes through -chardev, so keep only the chardev: form
			// (optionally mon:/mux-prefixed, still chardev-backed).
			if i+1 < len(args) {
				v := args[i+1]
				if isChardevBackedSerial(v) {
					out = append(out, a, v)
				} else {
					slog.Warn("Dropped captured direct serial/parallel endpoint", "option", a, "value", v)
				}
				i++
			}
			continue
		}

		// Deny capture-chosen host endpoints before the belt below:
		// fallthrough options (-tpmdev, -option-rom, -audiodev, ...) carry
		// host paths/console endpoints the allowlist/chardev rules do not
		// cover, and kata-shim emits none of them. They must never survive
		// verbatim: QEMU would open the capture-chosen path on this host.
		switch a {
		// Only options the switch above does not already handle belong here:
		// -fw_cfg/-kernel/-initrd/-append/-dtb/-bios/-pflash/-drive/-hda..-hdd/
		// -cdrom/-fda/-fdb/-parallel/-monitor/-pidfile/-D/-plugin/-trace/
		// -semihosting-config are consumed (kept sanitized or dropped) by
		// their named cases and never reach this belt; listing them again
		// was dead weight that had to be kept in sync by hand.
		case "-tpmdev", "-option-rom", "-rom", "-openfirmware", "-prom-env", "-ia64-firmware", "-audiodev", "-tftp", "-ftp", "-smb", "-semihosting", "-loadvm", "-d", "-trace-file", "-debugcon", "-osk":
			slog.Warn("Dropped captured host-endpoint option from cmdline", "option", a)
			i++ // consume the value; the loop increment consumes the option
			continue
		// -daemonize/-display/-vnc are consumed by named cases above and
		// never reach this belt (same dead entries as the case above).
		case "-S", "-nographic", "-snapshot", "-qmp-pretty", "-audio", "-net":
			slog.Warn("Dropped captured host-endpoint option from cmdline", "option", a)
			continue
		}
		a = substituteCapturedPaths(a, rw, srcSandboxKey, dstSandboxKey)
		// Belt for options this switch does not name (a future QEMU
		// path-bearing flag, or -machine/-cpu style key=value): any
		// fallthrough value carrying a host-path key gets the same
		// allowlist treatment as the named options above. Tokens reached
		// here are flag values the switch did not consume (e.g. the value
		// after an unknown -foo, or a bare positional); sanitize anyway
		// so script=/file=/path= outside the allowlist cannot ride
		// through a bare token (a disk image positional is a bare path,
		// left alone: no '=' means no drop in sanitizeCapturedOptValue).
		// Bare absolute positional (no '='), e.g. a disk image after an
		// unknown flag: QEMU treats it as a drive image. Keep only
		// allowlisted host paths; sandbox substitution above already ran.
		if !strings.Contains(a, "=") && filepath.IsAbs(a) && !isAllowedCapturedPath(a) &&
			!(rw.dstSandboxDir != "" && hasPathPrefix(a, rw.dstSandboxDir)) &&
			!(rw.dstNvdimmPath != "" && a == rw.dstNvdimmPath) {
			slog.Warn("Dropped bare absolute positional path from captured cmdline", "value", a)
			continue
		}
		a = sanitizeCapturedOptValue(a, rw)
		out = append(out, a)
		// A canonical value-taking option reached the fallthrough ("--machine"
		// / "-mach" / "-machine=..." spliced above): its value is the next
		// token. Emit it through the same substitutions/sanitize (host-path
		// keys dropped) so option+value pairing survives canonicalization
		// instead of stranding the value as a bare positional. The glued
		// case already spliced the value in as args[i+1].
		if valueTakingCapturedOption(a) && i+1 < len(args) {
			v := args[i+1]
			v = substituteCapturedPaths(v, rw, srcSandboxKey, dstSandboxKey)
			v = sanitizeCapturedOptValue(v, rw)
			out = append(out, v)
			i++
		}
	}

	// Append -incoming defer; do NOT add -daemonize. We keep QEMU in the
	// foreground so its stderr stays connected to the dest pod's logger
	// (daemonized QEMU silently closes stderr after fork).
	out = append(out, "-incoming", "defer")
	return binary, out, nil
}

// droppedCapturedDevices are -device/-object first tokens whose backend
// is a capture-chosen host endpoint (TPM state path, secret key file,
// crypto parameters file, shared-memory object) rather than guest
// hardware kata-shim emits. The pathname=/parameters-file= key allowlist
// already drops those paths; denying the backend too fails closed when
// QEMU treats a dangling device reference as fatal. rng-random is
// deliberately absent: kata-shim emits it for virtio-rng, and its
// filename= key is already allowlist-dropped.
var droppedCapturedDevices = map[string]struct{}{
	"tpm-emulator":           {},
	"tpm-tis":                {},
	"tpm-crb":                {},
	"secret":                 {},
	"secretkey":              {},
	"cryptodev-backend-lkcf": {},
	"filter-mirror":          {},
	"filter-redirector":      {},
	"filter-dump":            {},
	"colo-compare":           {},
	"ivshmem":                {},
	"ivshmem-plain":          {},
	"ivshmem-doorbell":       {},
	"usb-host":               {},
	"usb-redir":              {},
	"pci-testdev":            {},
}

// isDroppedCapturedDevice reports whether a -device/-object value names
// a dropped backend as its first comma token.
func isDroppedCapturedDevice(option, value string) bool {
	first, _, _ := strings.Cut(value, ",")
	_, dropped := droppedCapturedDevices[strings.TrimSpace(first)]
	return dropped
}

// isSocketChardev reports whether a -chardev value names the socket backend.
// Every other backend is a capture-chosen host endpoint:
// file (truncate/write a host path), udp (send to a capture-chosen
// host:port), pty/pipe (create host device nodes), stdio/vc (steal the
// dest job's console). kata-shim only emits socket chardevs.
func isSocketChardev(v string) bool {
	backend, _, _ := strings.Cut(v, ",")
	return strings.TrimSpace(backend) == "socket"
}

// isFileChardev reports whether a -chardev value names the file backend.
func isFileChardev(v string) bool {
	backend, _, _ := strings.Cut(v, ",")
	return strings.TrimSpace(backend) == "file"
}

// isChardevBackedSerial reports whether a -serial/-parallel value routes
// through a -chardev (chardev:<id>, optionally mon:/mux:-prefixed)
// rather than naming a direct endpoint (telnet:, unix:, file:, pty).
func isChardevBackedSerial(v string) bool {
	for _, prefix := range []string{"", "mon:", "mux:"} {
		rest, ok := strings.CutPrefix(v, prefix)
		if ok && strings.HasPrefix(rest, "chardev:") {
			id := rest[len("chardev:"):]
			return id != "" && !strings.ContainsAny(id, "/:,")
		}
	}
	return false
}

// qmpUnixPrefix is the QEMU URI scheme every path-backed monitor uses.
const qmpUnixPrefix = "unix:"

// pinQMPPath rewrites a -qmp value so the monitor socket is created at
// <dstSandboxDir>/<extraMonitorSocketName>, which is the same path
// spawnReplayedQEMU waits for and hands back as cfg.QMPSocket.
//
// The captured argv comes from a source pod this project does not trust
// (see the argv[0] pin below), and the dest job runs privileged with
// hostPID, hostNetwork, and hostPath mounts of /run/vc. A capture carrying
// `-qmp unix:path=/tmp/katamaran-cmdlines/evil.sock` would otherwise bind the
// migrated VM's QMP monitor on the dest host, letting any other process on
// the node drive the VM. Repinning also keeps replay working when the source
// and dest sandbox dirs differ, which is exactly what the caller waits for.
//
// Non-unix transports (tcp:, vsock:, none) carry no host path and pass
// through unchanged, as does a value with no address part.
func pinQMPPath(v, dstSandboxDir string) string {
	if dstSandboxDir == "" {
		return v
	}
	addr, opts := v, ""
	if comma := strings.IndexByte(v, ','); comma >= 0 {
		addr, opts = v[:comma], v[comma:]
	}
	if _, ok := strings.CutPrefix(addr, qmpUnixPrefix); !ok {
		return v
	}
	pinned := qmpUnixPrefix + "path=" + filepath.Join(dstSandboxDir, extraMonitorSocketName) + opts
	if v == pinned {
		return v
	}
	slog.Warn("Repinned captured -qmp socket to the dest sandbox dir", "was", v, "now", pinned)
	return pinned
}

// stripFDKeys removes fd, fds, vhostfd, vhostfds, and host/port/listen
// key=value pairs from a comma-separated QEMU arg value. Used when
// respawning a captured cmdline: fd= references point at file descriptors
// inherited from the kata-shim parent and are invalid in a fresh exec;
// host=/port=/listen= would replay a socket chardev as a capture-chosen
// TCP listener.
func stripFDKeys(v string) string {
	if !strings.Contains(v, "fd=") && !strings.Contains(v, "fds=") &&
		!strings.Contains(v, "host=") && !strings.Contains(v, "port=") &&
		!strings.Contains(v, "listen=") {
		return v
	}
	parts := strings.Split(v, ",")
	out := parts[:0]
	for _, p := range parts {
		k := p
		if eq := strings.IndexByte(p, '='); eq != -1 {
			k = p[:eq]
		}
		switch k {
		case "fd", "fds", "vhostfd", "vhostfds", "host", "port", "listen":
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, ",")
}

// maxCmdlineFileBytes bounds the captured cmdline read. A real QEMU argv
// is a few KB; ARG_MAX is 2MB. The file arrives over a hostPath mount from
// the source node, so an unbounded read would let a hostile source pod
// OOM the dest job before transformCmdline ever runs.
const maxCmdlineFileBytes = 2 << 20

// readCmdlineFile loads a captured QEMU cmdline file and returns the argv
// slice (including argv[0]).
func readCmdlineFile(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read cmdline file %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxCmdlineFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read cmdline file %s: %w", path, err)
	}
	if len(data) > maxCmdlineFileBytes {
		return nil, fmt.Errorf("cmdline file %s exceeds %d bytes", path, maxCmdlineFileBytes)
	}
	return parseCmdlineBytes(data), nil
}

// parseCmdlineBytes accepts either NUL-delimited (`/proc/<pid>/cmdline` raw)
// or newline-delimited (post-`tr '\0' '\n'`) cmdline data. NUL takes
// precedence: if the buffer contains any NUL byte it is split on NUL, else
// on newline. The NUL form is verbatim (kernel argv may legally contain a
// trailing CR in a value). The newline form strips one trailing CR per
// field: that form travels through text copies (kubectl cp, a Windows
// checkout of the captured file) that translate LF to CRLF, and a CR
// suffix would corrupt every token (binary name, flags, paths) on replay.
func parseCmdlineBytes(data []byte) []string {
	if bytes.IndexByte(data, 0) >= 0 {
		return strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	}
	parts := strings.Split(string(data), "\n")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSuffix(p, "\r")
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// captureSourceCmdline reads /proc/<pid>/cmdline for the source QEMU and
// writes it to outPath. The output directory is created if it
// does not exist. The caller (RunSource) emits the
// KATAMARAN_CMDLINE_AT / KATAMARAN_CMDLINE_B64 markers on success.
func captureSourceCmdline(qemuPID int, outPath string) error {
	src := filepath.Join("/proc", strconv.Itoa(qemuPID), "cmdline")
	// Bound the read like readCmdlineFile: a real QEMU argv is a few KB
	// (ARG_MAX 2MB), and this file is copied verbatim to the dest node.
	f, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxCmdlineFileBytes+1))
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	if len(raw) > maxCmdlineFileBytes {
		return fmt.Errorf("cmdline file %s exceeds %d bytes", src, maxCmdlineFileBytes)
	}
	args := parseCmdlineBytes(raw)
	if len(args) == 0 {
		return fmt.Errorf("captured cmdline for pid %d is empty", qemuPID)
	}

	if dir := filepath.Dir(outPath); dir != "." {
		// 0o700 keeps the captured cmdline out of reach of other UIDs sharing
		// the host /tmp via the cmdline-dir hostPath mount. Matches the dest
		// side's writeCmdlineTempFile, which uses the same dir.
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create cmdline output dir %s: %w", dir, err)
		}
	}
	// Write to a temp file in the same directory, fsync, then rename:
	// the path sits on a node-shared hostPath and readers (source
	// itself for the B64 marker, deploy/migrate.sh via kubectl cp)
	// read it while this process runs, so an in-place truncate+write
	// exposes a torn prefix and a crash mid-write leaves a half file
	// with no rollback. Rename publishes the complete bytes atomically;
	// CreateTemp's O_EXCL also keeps a coresident pod from pre-planting
	// a symlink at the predictable per-migration path.
	dir := filepath.Dir(outPath)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, ".cmdline-capture-*")
	if err != nil {
		return fmt.Errorf("create temp cmdline file under %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod %s: %w", tmpPath, err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return fmt.Errorf("publish %s: %w", outPath, err)
	}
	// Flush the directory entry so the rename survives a node crash, the
	// same durability contract migrationmeta.WriteMigrationMetaFile gives
	// its publish. Without it a crash can lose the rename while the file
	// contents stay synced.
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("sync directory %s after publishing %s: %w", dir, outPath, err)
	}
	return nil
}

// syncDir flushes a directory entry so a completed rename survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil && closeErr != nil {
		return errors.Join(syncErr, closeErr)
	}
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

// findSrcSandboxDir scans the captured cmdline for the source's
// /run/vc/vm/<uuid>/ prefix, used to remap to the dest sandbox dir. We look
// for any token containing the sandbox root and trim the suffix at the
// next '/'. Returns ("", "") if no such token is found.
//
// The sandbox UUID is the directory's basename. Several tokens reference
// this path (qmp socket, vhostfs socket, hmp pipe, etc.); the first match
// wins because they all carry the same sandbox UUID.
func findSrcSandboxDir(args []string, sandboxRoot string) (sandboxDir, sandboxID string) {
	cleanRoot := filepath.Clean(sandboxRoot)
	prefix := cleanRoot + string(filepath.Separator)
	if cleanRoot == string(filepath.Separator) {
		prefix = cleanRoot
	}
	for _, a := range args {
		// arg may contain other text before the prefix (e.g. socket=), so find it.
		idx := strings.Index(a, prefix)
		if idx < 0 {
			continue
		}
		rest := a[idx+len(prefix):]
		end := strings.IndexAny(rest, "/,= \t")
		if end < 0 {
			end = len(rest)
		}
		id := rest[:end]
		if id == "" {
			continue
		}
		return prefix + id, id
	}
	return "", ""
}

// spawnReplayedQEMU performs the full destination cmdline-replay flow:
//
//  1. Reads cfg.ReplayCmdlineFile.
//  2. Computes path substitutions from the captured cmdline against
//     cfg.QMPSocket's parent (which is also the synthetic dest sandbox dir).
//  3. Copies the source nvdimm image to a writable temp file on dest.
//  4. Starts virtiofsd with --migration-on-error=guest-error.
//  5. Spawns the destination QEMU with the transformed cmdline plus
//     -incoming defer. QEMU stays in the foreground so its stderr keeps
//     flowing to the dest pod's logger. It runs in the current process's
//     network namespace (the dest job is intentionally not hostNetwork
//     so it has its own pod IP).
//  6. Waits for the QEMU QMP socket to appear under the dest sandbox dir.
//
// On success cfg.QMPSocket points at a live QMP socket and the caller can
// proceed with the normal RunDestination flow. The function does not
// return cleanup handles: virtiofsd and QEMU are left running until they
// terminate naturally (dest job pod teardown). This matches e2e.sh, which
// also leaks them and relies on pod GC.
//
// Mutates cfg.QMPSocket to point at the spawned QEMU's monitor socket.
func spawnReplayedQEMU(ctx context.Context, cfg *DestConfig) error {
	// Idempotency guard: a retried dest execution against the same
	// DestConfig (in-pod retry of RunDestination) would otherwise spawn a
	// second virtiofsd+QEMU pair fighting over the same sockets/tap. A
	// completed spawn on this cfg with its QMP socket still present is
	// the converged state: converge on it instead of respawning. Keyed on
	// replaySpawned (stamped only here on success), not the socket alone:
	// a stale socket from a previous dest-pod incarnation must still fall
	// through to the wipe-and-respawn below. A vanished socket clears the
	// stamp and likewise falls through.
	if cfg.replaySpawned {
		dstSandboxID := cfg.SandboxID
		if dstSandboxID == "" {
			dstSandboxID = destReplayDefaultSandbox
		}
		dstSocket := filepath.Join(sandboxRoot, dstSandboxID, extraMonitorSocketName)
		if cfg.QMPSocket == dstSocket {
			if fi, serr := os.Stat(dstSocket); serr == nil && fi.Mode()&os.ModeSocket != 0 {
				slog.Info("Replayed QEMU already running; skipping duplicate spawn", "qmp_socket", dstSocket, "pid", cfg.replayQEMUPID)
				return nil
			}
			cfg.replaySpawned = false
			cfg.replayQEMUPID = 0
			cfg.replayVirtiofsdPID = 0
		}
	}
	args, err := readCmdlineFile(cfg.ReplayCmdlineFile)
	if err != nil {
		return err
	}
	if len(args) < 2 {
		return fmt.Errorf("cmdline file %s has too few args (%d), need argv[0] + at least one flag", cfg.ReplayCmdlineFile, len(args))
	}

	dstSandboxID := cfg.SandboxID
	if dstSandboxID == "" {
		dstSandboxID = destReplayDefaultSandbox
	}
	dstSandboxDir := filepath.Join(sandboxRoot, dstSandboxID)
	dstSocket := filepath.Join(dstSandboxDir, extraMonitorSocketName)

	srcSandboxDir, srcSandboxID := findSrcSandboxDir(args, sandboxRoot)
	if srcSandboxDir == "" {
		// Fall back to dst sandbox dir as both src and dst: substitution
		// becomes a no-op but at least the cmdline is still usable when the
		// source happened to use the same path layout (rare).
		slog.Warn("Could not locate source sandbox dir in captured cmdline; skipping path substitution", "sandbox_root", sandboxRoot)
	}

	srcNvdimm := extractNvdimmPath(args)
	dstNvdimm := ""
	// Set once dest QEMU has been spawned successfully; until then any
	// error path must delete dstNvdimm (see the defer below).
	qemuSpawned := false
	if srcNvdimm != "" {
		dstNvdimm, err = copyNvdimmImage(srcNvdimm)
		if err != nil {
			return fmt.Errorf("copy nvdimm image: %w", err)
		}
		slog.Info("Copied nvdimm image to writable dest path", "src", srcNvdimm, "dst", dstNvdimm)
		// The writable copy is a multi-hundred-MB temp artifact only
		// needed once dest QEMU maps it via mem-path=. If any step below
		// fails before the spawn, remove it so crash-looping in-pod
		// retries don't accumulate orphaned images under /tmp. Disarmed
		// once QEMU is running: from then on the file is live VM state.
		defer func() {
			if qemuSpawned {
				return
			}
			if rmErr := os.Remove(dstNvdimm); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Warn("Failed to remove temporary nvdimm image after failed spawn", "path", dstNvdimm, "error", rmErr)
			}
		}()
	}

	// Ensure dest sandbox dir + virtiofs shared dir exist before QEMU starts.
	if err := os.MkdirAll(dstSandboxDir, 0o755); err != nil {
		return fmt.Errorf("create dest sandbox dir %s: %w", dstSandboxDir, err)
	}
	// Wipe stale sockets from prior failed attempts so waitForSocket doesn't
	// return immediately on a leftover file. The dest sandbox dir is reused
	// across restart attempts of the dest job pod. A removal that fails
	// leaves a dead socket path that waitForSocket would report as ready, so
	// surface it instead of starting QEMU against a socket nobody serves.
	for _, name := range []string{extraMonitorSocketName, vhostFsSocketName, consoleSocketName} {
		p := filepath.Join(dstSandboxDir, name)
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale socket %s: %w", p, err)
		}
	}
	sharedDir := filepath.Join(kataSharedSandboxRoot, dstSandboxID, "shared")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		return fmt.Errorf("create virtiofs shared dir %s: %w", sharedDir, err)
	}

	// Pre-create the tap interface QEMU expects. Without this, QEMU's
	// `-netdev tap,ifname=<tap>,script=no` falls back to running an
	// ifup script and fails. Idempotent: ignore "exists" errors.
	// Honor the configured TapIface so the interface matches both the
	// ifname injected into the netdev below and the sch_plug qdisc that
	// RunDestination installs on cfg.TapIface.
	tapName := cfg.TapIface
	if tapName == "" {
		tapName = DefaultTapIface
	}
	if err := setupTapIface(ctx, tapName); err != nil {
		return fmt.Errorf("setup tap iface: %w", err)
	}

	// Start virtiofsd. scripts/e2e.sh starts it via node_nohup_bg; we use exec.Cmd with
	// stdio wired to slog instead of a tty, so the process survives our exit
	// if needed.
	vhostSock := filepath.Join(dstSandboxDir, vhostFsSocketName)
	virtiofsdPID, err := startVirtiofsd(ctx, vhostSock, sharedDir)
	if err != nil {
		return fmt.Errorf("start virtiofsd: %w", err)
	}
	cfg.replayVirtiofsdPID = virtiofsdPID
	// Until dest QEMU is up and takes over the sandbox, virtiofsd is this
	// attempt's orphan risk: every return below before qemuSpawned must
	// kill it, or a crash-loop retry spawns another holding the vhost
	// socket (the next attempt unlinks the stale socket and hides the
	// pile-up). Disarmed once QEMU is spawned and its socket appears,
	// mirroring the nvdimm defer above.
	virtiofsdLive := true
	defer func() {
		if virtiofsdLive {
			killDetachedProcess(virtiofsdPID)
			cfg.replayVirtiofsdPID = 0
		}
	}()

	_, qemuArgs, err := transformCmdline(args, cmdlineRewrite{
		srcSandboxDir: srcSandboxDir,
		dstSandboxDir: dstSandboxDir,
		srcSandboxID:  srcSandboxID,
		dstSandboxID:  dstSandboxID,
		srcNvdimmPath: srcNvdimm,
		dstNvdimmPath: dstNvdimm,
		tapIface:      tapName,
	})
	if err != nil {
		return fmt.Errorf("transform cmdline: %w", err)
	}
	// Do not trust argv[0] from the captured cmdline as the binary to exec:
	// a compromised source pod could write an arbitrary path there and use
	// cmdline replay as a vector to exec a non-QEMU binary on the dest node.
	// Pin to the configured override or the bundled Kata QEMU path.
	defaultQEMU, qemuErr := destReplayQEMUBinary()
	binary := cfg.QEMUBinary
	if binary == "" {
		if qemuErr != nil {
			return qemuErr
		}
		binary = defaultQEMU
	}
	if !filepath.IsAbs(binary) {
		if qemuErr != nil {
			return qemuErr
		}
		slog.Warn("configured QEMU binary is not absolute, falling back to default", "configured", binary, "fallback", defaultQEMU)
		binary = defaultQEMU
	}

	slog.Info("Spawning destination QEMU via cmdline replay",
		"binary", binary,
		"args_count", len(qemuArgs),
		"dst_sandbox_dir", dstSandboxDir,
		"qmp_socket", dstSocket,
	)
	qemuPID, err := spawnDetachedProcess(binary, qemuArgs)
	if err != nil {
		return fmt.Errorf("spawn dest QEMU: %w", err)
	}
	cfg.replayQEMUPID = qemuPID
	qemuSpawned = true

	if err := waitForSocket(ctx, dstSocket, destReplaySocketWaitTotal); err != nil {
		// Same orphan as startVirtiofsd: QEMU bound no QMP socket, so
		// nothing will ever talk to it. Kill it (monitor reaps) and
		// clear the spawned stamp so the deferred nvdimm cleanup
		// fires and a retry respawns instead of converging on a dead
		// pid via the replaySpawned idempotency guard.
		killDetachedProcess(qemuPID)
		qemuSpawned = false
		cfg.replayQEMUPID = 0
		return fmt.Errorf("dest QEMU QMP socket %s did not appear: %w", dstSocket, err)
	}
	slog.Info("Destination QEMU is up; QMP socket ready", "qmp_socket", dstSocket)
	virtiofsdLive = false

	cfg.QMPSocket = dstSocket
	cfg.replaySpawned = true
	return nil
}

// copyNvdimmImage copies the source nvdimm image to a writable file under
// /tmp. The destination QEMU writes nvdimm pages received from the source
// during migration; mapping the kata-supplied readonly image read-only would
// SIGSEGV the dest QEMU on the first received nvdimm page (see the project
// memory: "Fix 1: Writable nvdimm on destination").
func copyNvdimmImage(src string) (string, error) {
	// O_NOFOLLOW refuses to open the path if its final component is a symlink.
	// Combined with isAllowedNvdimmPath's prefix allowlist this prevents a
	// crafted source-pod cmdline from pointing dest at a symlink under
	// /opt/kata/ (or another allowed root) that resolves to an arbitrary
	// host file the dest process would otherwise read into the writable copy.
	in, err := openNoFollow(src)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()
	if fi, err := in.Stat(); err != nil {
		return "", fmt.Errorf("stat %s: %w", src, err)
	} else if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("nvdimm image %s is not a regular file (mode %s)", src, fi.Mode())
	}

	out, err := os.CreateTemp(nvdimmTempDir, "kata-dst-nvdimm-*.img")
	if err != nil {
		return "", fmt.Errorf("create temp nvdimm: %w", err)
	}
	path := out.Name()
	if err := copyAndClose(out, path, src, in); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// copyAndClose copies src into dst and closes dst on every exit path. Close is
// the durability boundary for its caller: the resulting path is handed to a
// live VM as its block backend, so a close that could not flush is reported as
// a copy failure rather than a silently short file. srcPath only names the
// source in the error message.
// nvdimmCopyBufSize sizes the copy buffer for the nvdimm image copy:
// io.Copy's 32 KiB default would issue one write syscall per 32 KiB of an
// image that can span gigabytes, so amortize over 1 MiB chunks.
const nvdimmCopyBufSize = 1 << 20

func copyAndClose(dst io.WriteCloser, dstPath, srcPath string, src io.Reader) error {
	if _, err := io.CopyBuffer(dst, src, make([]byte, nvdimmCopyBufSize)); err != nil {
		_ = dst.Close()
		return fmt.Errorf("copy %s -> %s: %w", srcPath, dstPath, err)
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("close %s: %w", dstPath, err)
	}
	return nil
}

// setupTapIface creates and brings up a tap device by name. Package-level
// var so tests can stub it without needing CAP_NET_ADMIN.
var setupTapIface = func(ctx context.Context, name string) error {
	if err := runCmd(ctx, "ip", "tuntap", "add", "dev", name, "mode", "tap"); err != nil {
		slog.Warn("ip tuntap add failed (probably already exists)", "error", err, "iface", name)
		// The warn above assumes the tap already exists, but the ip link set up below
		// succeeds on a pre-existing interface only; if add failed for any other reason
		// that second call fails too and its error names the whole operation.
	}
	if err := runCmd(ctx, "ip", "link", "set", name, "up"); err != nil {
		return fmt.Errorf("ip link set %s up: %w", name, err)
	}
	return nil
}

// startVirtiofsd spawns virtiofsd in the background. Mirrors the flag set
// from scripts/e2e.sh. --migration-on-error=guest-error is the critical bit:
// without it, inode-state mismatches between source and dest virtiofsd
// would abort the migration mid-stream.
func startVirtiofsd(ctx context.Context, socketPath, sharedDir string) (int64, error) {
	args := []string{
		"--socket-path=" + socketPath,
		"--shared-dir=" + sharedDir,
		"--cache=auto",
		"--thread-pool-size=1",
		"--announce-submounts",
		"--sandbox=none",
		"--migration-on-error=guest-error",
	}
	pid, err := spawnDetachedProcess(destReplayVirtiofsd, args)
	if err != nil {
		return 0, err
	}
	if err := waitForSocket(ctx, socketPath, destReplayVirtiofsdSocketWait); err != nil {
		// The spawn succeeded but the daemon never bound its socket:
		// error-returning here without killing it orphans virtiofsd on
		// the dest node holding the shared dir and socket path, and a
		// crash-loop retry spawns another (each retry's unlink of the
		// stale socket hides the pile-up). Kill by pid; the monitor
		// goroutine in spawnDetachedProcess reaps it via Wait.
		killDetachedProcess(pid)
		return 0, fmt.Errorf("virtiofsd socket %s did not appear: %w", socketPath, err)
	}
	return pid, nil
}

type logWriter struct {
	process string
	stream  string
	// mu serialises Write/flush on pending. os/exec documents that a
	// Writer shared by Stdout and Stderr may be called concurrently, and
	// flush runs on the Wait goroutine while a copy goroutine can still
	// be writing; without it the pending reslice races and can panic
	// (slice bounds out of range) or emit torn lines.
	mu sync.Mutex
	// pending holds the tail of a line whose newline has not arrived yet.
	// os/exec reads the child's pipe in fixed-size chunks, so one Write can
	// end in the middle of a UTF-8 sequence or a line; logging that chunk on
	// its own emits invalid UTF-8 and splits one diagnostic across records.
	pending []byte
}

const maxChildProcessLogLine = 4096

func (w *logWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending = append(w.pending, p...)
	// Scan once from a mark, then compact the tail with one copy: reslicing
	// per line would leave pending's start creeping forward, so appends
	// eventually realloc-copy the live tail on every Write even though the
	// line buffer never exceeds maxChildProcessLogLine plus one write chunk.
	consumed := 0
	for {
		nl := bytes.IndexByte(w.pending[consumed:], '\n')
		if nl < 0 {
			break
		}
		line := w.pending[consumed : consumed+nl]
		consumed += nl + 1
		w.emit(line)
	}
	if consumed > 0 {
		w.pending = append(w.pending[:0], w.pending[consumed:]...)
	}
	// A child that logs without newlines must not grow pending without bound.
	// Flush whole lines' worth; the trailing partial line stays buffered.
	// Cut grapheme-safely, not at the raw byte cap: cutting inside a
	// multibyte sequence would hand emit() a partial head and a partial
	// tail, each sanitized to U+FFFD, corrupting one character into two
	// replacement characters (e.g. an astral emoji straddling byte 4096),
	// and a rune-boundary cut can still split a combining/ZWJ cluster.
	cut := 0
	for len(w.pending)-cut > maxChildProcessLogLine {
		n := logging.TruncateUTF8PrefixBytes(w.pending[cut:], maxChildProcessLogLine)
		w.emit(w.pending[cut : cut+n])
		cut += n
	}
	if cut > 0 {
		w.pending = append(w.pending[:0], w.pending[cut:]...)
	}
	return len(p), nil
}

// flush emits the trailing partial line when the child exits mid-line.
func (w *logWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		return
	}
	w.emit(w.pending)
	w.pending = nil
}

// emit logs one line, dropping a trailing CR and cutting an over-long line on
// a UTF-8 boundary so the record stays valid text.
func (w *logWriter) emit(raw []byte) {
	raw = bytes.TrimRight(raw, "\r")
	if len(raw) == 0 {
		return
	}
	truncated := false
	if len(raw) > maxChildProcessLogLine {
		// Sanitize first so the grapheme cut sees the same runes the
		// record will carry: ToValidUTF8 can expand invalid bytes past
		// the cap, so cut after sanitizing, not before.
		if !utf8.Valid(raw) {
			raw = []byte(sanitizeInvalidUTF8(string(raw)))
		}
		raw = raw[:logging.TruncateUTF8PrefixBytes(raw, maxChildProcessLogLine)]
		truncated = true
	}
	// Child output is arbitrary bytes, not necessarily UTF-8 (provider
	// diagnostics routinely emit latin-1 or raw bytes). Replace each
	// invalid byte with U+FFFD so the valid suffix survives: trimming
	// from the tail until Valid would discard every valid byte after the
	// first bad one.
	// A cut that lands inside a multibyte sequence leaves a partial rune at
	// the tail. Drop it: slog's JSON handler would otherwise escape the
	// invalid bytes, and the text handler would print garbage. Invalid
	// bytes anywhere else in the line (child emitted non-UTF-8, e.g.
	// latin-1) must not discard the whole line: replacing from the first
	// invalid rune preserves the valid prefix and suffix instead of
	// trimming from the end until nothing remains.
	if !utf8.Valid(raw) {
		raw = []byte(sanitizeInvalidUTF8(string(raw)))
		truncated = true
	}
	if len(raw) == 0 {
		return
	}
	level := slog.LevelInfo
	if w.stream == "stderr" {
		level = slog.LevelWarn
	}
	slog.Log(context.Background(), level, "child process output", "process", w.process, "stream", w.stream, "output", string(raw), "truncated", truncated)
}

// spawnDetachedProcess launches name+args as a detached child process.
// Stdout and stderr are captured line-by-line into slog (INFO for stdout,
// WARN for stderr) so QEMU/virtiofsd diagnostics land in the dest job log.
// The child is not waited on synchronously; a goroutine logs its exit while
// QEMU and virtiofsd run for the lifetime of the dest pod.
//
// We deliberately do not use exec.CommandContext because the context's
// cancellation should not kill QEMU mid-migration: QEMU exits on its own
// when migration completes (or when the dest job pod is torn down).
//
// The seam returns the child PID directly so no package global carries it
// between spawn and caller (the previous lastSpawnedPID/lastVirtiofsdPID
// globals raced if two spawns ever overlapped).
var spawnDetachedProcess = func(name string, args []string) (int64, error) {
	cmd := exec.Command(name, args...) // #nosec G204 -- args sourced from captured QEMU cmdline + fixed flag set
	stdout := &logWriter{process: name, stream: "stdout"}
	stderr := &logWriter{process: name, stream: "stderr"}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// Own process group so a startup-failure kill reaches helpers the
	// child forked, not just the child (see killProcessTree).
	setProcessGroup(cmd)
	start := migrationNow()
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start %s: %w", name, err)
	}
	pid := int64(cmd.Process.Pid)
	slog.Info("child process started", "process", name, "pid", cmd.Process.Pid)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("child process monitor panic", "process", name, "pid", cmd.Process.Pid, "panic", rec, "stack", string(debug.Stack()))
			}
		}()
		err := cmd.Wait()
		// Wait drains both pipes, so anything still buffered is a final line
		// the child wrote without a trailing newline.
		stdout.flush()
		stderr.flush()
		elapsed := migrationNow().Sub(start).Round(time.Millisecond)
		if err != nil {
			slog.Warn("child process exited with error", "process", name, "pid", cmd.Process.Pid, "duration_ms", logging.DurationMS(elapsed), "error", err)
			return
		}
		slog.Info("child process exited", "process", name, "pid", cmd.Process.Pid, "duration_ms", logging.DurationMS(elapsed))
	}()
	return pid, nil
}

// killDetachedProcess terminates a child started by spawnDetachedProcess
// when its startup has failed. The monitor goroutine reaps it (Wait), so
// this only signals: no zombie, no orphan. The signal goes to the child's
// process group (spawnDetachedProcess puts it in its own group), so helpers
// the child forked die with it instead of surviving under a dead leader and
// holding the QMP/virtiofsd socket. SIGKILL (not SIGTERM): the child failed
// to reach its serving state, so there is no graceful shutdown state worth
// preserving, and a wedged child must still die.
var killDetachedProcess = func(pid int64) {
	if pid <= 0 {
		return
	}
	if err := killProcessTree(pid); err != nil {
		slog.Warn("failed to kill spawned child after startup failure", "pid", pid, "error", err)
	}
}

// waitForSocket polls until path exists as a UNIX socket or total elapses.
// Returns ctx.Err() if the context is cancelled first, else a "did not
// appear" error after the deadline.
var waitForSocket = func(ctx context.Context, path string, total time.Duration) error {
	// Elapsed-time budget via Sub on monotonic readings: After(…)
	// compares wall-clock readings only, so a backward clock step would
	// hang past total and a forward step would time out early.
	start := migrationNow()
	for {
		if fi, err := os.Stat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return nil
		}
		if migrationNow().Sub(start) > total {
			return fmt.Errorf("timed out after %s", total)
		}
		timer := time.NewTimer(destReplaySocketPollInterval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}
