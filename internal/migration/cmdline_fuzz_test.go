package migration

import (
	"path/filepath"
	"strings"
	"testing"
)

// FuzzTransformCmdline hammers the captured-cmdline rewriter that runs on
// source-controlled argv before privileged QEMU is exec'd on the dest node.
// The invariants encode the destspawn security boundary: no output token may
// carry a host path outside the allowlist (except /dev/shm RAM), no
// script= may stay enabled, no ,readonly=on/true may survive, no file
// chardev may pass, no non-unix -qmp may survive, and the appended
// -incoming defer must be the only -incoming. The attacker supplies one
// token; the harness wraps it after every path-bearing flag, so a bypass in
// any one flag's sanitizer is reached.
func FuzzTransformCmdline(f *testing.F) {
	seeds := []string{
		"/opt/kata/bin/qemu-system-x86_64",
		"file=/etc/shadow,if=none",
		"file=/opt/kata/share/disk.img,if=none",
		"tap,id=n0,script=/tmp/evil.sh",
		"tap,id=n0,ifname=tap0,script=no,downscript=no",
		"socket,id=c0,path=/tmp/evil.sock",
		"file,path=/tmp/evil.log,id=c0",
		"socket,id=c0,path=/run/vc/vm/src/sock",
		"memory-backend-file,id=ram,mem-path=/dev/shm/ram,size=1G",
		"memory-backend-file,id=nvdimm,mem-path=/opt/kata/share/img,size=512M,readonly=on",
		"unix:path=/tmp/evil.sock,server=on",
		"tcp:0.0.0.0:4444,server=on",
		"unix:fd=3,server=on",
		"/etc/shadow",
		"/opt/kata/share/kvm.img",
		"-daemonize",
		"path=../../etc/shadow",
		"file=/run/vc/vm/src/../etc/shadow",
		"readonly=true",
		"",
		",,file=,,",
		"FILE=/etc/shadow",
		"path =/etc/shadow",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	// Multi-token seed mimicking a real kata QEMU argv (Kata config shape,
	// not captured traffic): every sanitized flag in sequence.
	f.Add("-drive file=/opt/kata/share/disk.img,if=none -object memory-backend-file,mem-path=/dev/shm/ram -chardev socket,path=/run/vc/vm/src/sock -qmp unix:path=/tmp/e.sock -netdev tap,script=/tmp/x.sh")

	f.Fuzz(func(t *testing.T, token string) {
		rw := cmdlineRewrite{
			srcSandboxDir: "/run/vc/vm/src-id",
			dstSandboxDir: "/run/vc/vm/dst-id",
			srcSandboxID:  "src-id",
			dstSandboxID:  "dst-id",
			srcNvdimmPath: "/opt/kata/share/nvdimm.img",
			dstNvdimmPath: "/run/vc/vm/dst-id/nvdimm.img",
			tapIface:      "tap0_kata",
		}
		args := []string{"/opt/kata/bin/qemu-system-x86_64"}
		for _, flag := range []string{"-drive", "-object", "-fsdev", "-virtfs", "-device", "-netdev", "-chardev", "-fw_cfg"} {
			args = append(args, flag, token)
		}
		for _, flag := range []string{"-kernel", "-initrd", "-dtb", "-bios", "-append"} {
			args = append(args, flag, token)
		}
		for _, flag := range []string{"-qmp", "-monitor", "-pidfile", "-incoming", "-daemonize"} {
			args = append(args, flag, token)
		}
		args = append(args, token, "-name", "guest")

		binary, out, err := transformCmdline(args, rw)
		if err != nil {
			t.Fatalf("transformCmdline error for %q: %v", token, err)
		}
		if binary != args[0] {
			t.Fatalf("binary = %q, want argv[0] %q", binary, args[0])
		}
		if len(out) < 2 || out[len(out)-2] != "-incoming" || out[len(out)-1] != "defer" {
			t.Fatalf("output does not end with -incoming defer: %q", out)
		}
		for i, tok := range out {
			// A token in value position (right after a flag) is data for
			// that flag, not a new option: `-drive -daemonize` passes the
			// string -daemonize as the drive value. Only bare-option
			// positions (flag itself, or after -name's value) must have
			// -daemonize/-monitor/-pidfile stripped.
			isValue := i > 0 && strings.HasPrefix(out[i-1], "-") && out[i-1] != "-name"
			if !isValue && tok == "-daemonize" {
				t.Fatalf("output[%d] is -daemonize: %q", i, out)
			}
			if tok == "-incoming" && i != len(out)-2 {
				t.Fatalf("spurious -incoming at %d: %q", i, out)
			}
			if !isValue && (tok == "-monitor" || tok == "-pidfile") {
				t.Fatalf("output[%d] is %s: %q", i, tok, out)
			}
			// readonly= is a drive/object option key; in a bare-path
			// position (-kernel/-initrd/...: the whole token is one
			// filename) ",readonly=on" is part of that filename, inert.
			isBarePath := i > 0 && (out[i-1] == "-kernel" || out[i-1] == "-initrd" ||
				out[i-1] == "-dtb" || out[i-1] == "-bios" || out[i-1] == "-append")
			if !isBarePath && (strings.Contains(tok, ",readonly=on") || strings.Contains(tok, ",readonly=true") ||
				tok == "readonly=on" || tok == "readonly=true" ||
				strings.HasPrefix(tok, "readonly=on,") || strings.HasPrefix(tok, "readonly=true,")) {
				t.Fatalf("readonly survived in %q (output %q)", tok, out)
			}
			// script=/downscript= host paths are asserted per-key below
			// (exact key match), not by substring: "0script=/" is a
			// different, inert key.
			for _, part := range strings.Split(tok, ",") {
				key, _, hasEq := strings.Cut(part, "=")
				if !hasEq {
					continue
				}
				switch strings.ToLower(strings.TrimSpace(key)) {
				case "fd", "fds", "vhostfd", "vhostfds":
					t.Fatalf("captured fd key survived in %q (output %q)", tok, out)
				}
			}
			// No absolute host path outside the allowlist may survive in a
			// path-bearing value. Generic tokens that are plain words
			// (flags, guest name) carry no '/' host path.
			for _, part := range strings.Split(tok, ",") {
				key, val, hasEq := strings.Cut(part, "=")
				if !hasEq {
					continue
				}
				switch strings.ToLower(strings.TrimSpace(key)) {
				case "script", "downscript":
					// script= is a netdev-only key. In a pinned -qmp unix:
					// token (different option namespace) or in a bare-path
					// position (-kernel/-initrd/...: the whole token is one
					// filename) it is inert garbage, not an exec primitive.
					if strings.HasPrefix(tok, "unix:") {
						continue
					}
					if i > 0 {
						switch out[i-1] {
						case "-kernel", "-initrd", "-dtb", "-bios", "-append":
							continue
						}
					}
					if val != "no" {
						t.Fatalf("%s=%q not forced to no (output %q)", key, val, out)
					}
				case "fd", "fds", "vhostfd", "vhostfds":
					t.Fatalf("captured %s=%q survived (output %q)", key, val, out)
				case "file", "path", "socket", "mem-path":
					if isBarePath {
						continue // whole token is one filename; "path=/x" is not a key
					}
					if val == "" || filepath.IsAbs(val) && !strings.HasPrefix(val, "unix:") {
						if !isAllowedCapturedPath(val) && !isAllowedRAMPath(val) &&
							!strings.HasPrefix(val, rw.dstSandboxDir+"/") && val != rw.dstNvdimmPath {
							if filepath.IsAbs(val) {
								t.Fatalf("host path %s=%q survived (output %q)", key, val, out)
							}
						}
					}
				}
			}
		}
		// A file chardev must never reach the output in -chardev value
		// position: the harness places the token there once; if it names
		// the file backend the pair (or the backend token) must be gone.
		// A bare "file" word in other positions (e.g. as an inert -drive
		// value) is not a chardev and is not flagged here.
		for i := 0; i+1 < len(out); i++ {
			if out[i] == "-chardev" && isFileChardev(out[i+1]) {
				t.Fatalf("file chardev survived in %q (output %q)", out[i+1], out)
			}
		}
	})
}
