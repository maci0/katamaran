package migration

import (
	"strings"
	"testing"
)

// TestTransformCmdline_LongOptionSpelling pins the "--name ≡ -name"
// normalization at the top of transformCmdline's loop. QEMU's getopt
// parser accepts a double dash in place of a single one, so every
// dangerous single-dash option the sanitizer drops or repins must be
// equally neutralized under its double-dash spelling; before the fold,
// "--qmp tcp:...", "--monitor ...", "--incoming ...", "--vnc ...",
// "--plugin ..." and "--daemonize" all survived verbatim and re-bound a
// capture-chosen endpoint (or loaded a host library) on the dest host.
func TestTransformCmdline_LongOptionSpelling(t *testing.T) {
	t.Parallel()
	rw := cmdlineRewrite{
		srcSandboxDir: "/run/vc/vm/src-id",
		dstSandboxDir: "/run/vc/vm/dst-id",
		srcSandboxID:  "src-id",
		dstSandboxID:  "dst-id",
		tapIface:      "tap0",
	}
	mustNotContain := []string{"--", "tcp:", "/tmp/evil", "0.0.0.0:4444", "0.0.0.0:5900"}
	// Option tokens that must not survive as standalone argv entries
	// (the repinned -qmp path legitimately contains "extra-monitor.sock").
	mustNotToken := map[string]bool{"-daemonize": true, "-monitor": true, "-plugin": true, "-vnc": true, "-display": true}
	cases := [][]string{
		{"qemu", "--plugin", "/tmp/evil.so"},
		{"qemu", "--qmp", "tcp:0.0.0.0:4444,server=on"},
		{"qemu", "--qmp", "unix:path=/tmp/evil.sock,server=on"},
		{"qemu", "--monitor", "unix:path=/tmp/evil.sock,server=on"},
		{"qemu", "--incoming", "tcp:0.0.0.0:4444"},
		{"qemu", "--vnc", "0.0.0.0:5900"},
		{"qemu", "--display", "vnc=0.0.0.0:0"},
		{"qemu", "--daemonize"},
		{"qemu", "--chardev", "file,path=/tmp/evil.log,id=c0"},
		{"qemu", "--kernel", "/etc/passwd"},
	}
	for _, in := range cases {
		_, out, err := transformCmdline(in, rw)
		if err != nil {
			t.Fatalf("transformCmdline(%q): %v", in, err)
		}
		// The only -incoming allowed is the appended defer pair.
		if len(out) < 2 || out[len(out)-2] != "-incoming" || out[len(out)-1] != "defer" {
			t.Fatalf("transformCmdline(%q) = %q, want trailing -incoming defer", in, out)
		}
		joined := strings.Join(out, " ")
		for _, bad := range mustNotContain {
			if strings.Contains(joined, bad) {
				t.Fatalf("transformCmdline(%q) = %q still carries %q", in, out, bad)
			}
		}
		for _, tok := range out {
			if mustNotToken[tok] {
				t.Fatalf("transformCmdline(%q) = %q still carries option %q", in, out, tok)
			}
		}
	}
	// A kept option is emitted under its single-dash spelling: the
	// unvetted double-dash form never reaches exec.
	_, out, err := transformCmdline([]string{"qemu", "--drive", "file=/opt/kata/share/disk.img,if=none"}, rw)
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	if joined := strings.Join(out, " "); !strings.Contains(joined, "-drive file=/opt/kata/share/disk.img") || strings.Contains(joined, "--drive") {
		t.Fatalf("kept --drive emitted as %q, want single-dash spelling", out)
	}
	// "--netdev" gets the full -netdev treatment (ifname/script pinning),
	// not the fallthrough belt.
	_, out, err = transformCmdline([]string{"qemu", "--netdev", "tap,id=n0,script=/tmp/evil.sh"}, rw)
	if err != nil {
		t.Fatalf("transformCmdline: %v", err)
	}
	if joined := strings.Join(out, " "); !strings.Contains(joined, "script=no") || strings.Contains(joined, "/tmp/evil.sh") {
		t.Fatalf("--netdev tap script= not forced off: %q", out)
	}
}
