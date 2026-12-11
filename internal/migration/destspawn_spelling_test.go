package migration

import (
	"slices"
	"strings"
	"testing"
)

// The captured cmdline is untrusted (source node/pod) and replayed into a
// privileged QEMU on the destination host. QEMU accepts "--opt", "-opt=value",
// unambiguous long-option abbreviations, and glued "-opt<value>" spellings;
// transformCmdline must apply its deny/repin rules to every spelling, not
// just the kata-shim's exact "-opt value" form.
func TestTransformCmdline_OptionSpellingBypasses(t *testing.T) {
	t.Parallel()
	dstDir := "/run/vc/vm/dst-uuid"
	forbidden := []string{
		"/etc/evil", "/etc/shadow", "/tmp/evil.sock", "/tmp/evil.so",
		"tcp:127.0.0.1:4444", "exec:cat>/tmp/pwn", "file:/etc/evil",
		"unix:/tmp/evil", "script=/tmp/evil.sh", "path=/etc/evil",
		"-plugin", "migrate",
	}
	cases := [][]string{
		{"qemu", "--chardev", "file,path=/etc/evil,id=c0"},
		{"qemu", "-chardev=file,path=/etc/evil,id=c0"},
		{"qemu", "-chardevfile,path=/etc/evil,id=c0"},
		{"qemu", "-char=dev", "file,path=/etc/evil,id=c0"},
		{"qemu", "--plugin", "/tmp/evil.so"},
		{"qemu", "-plugin=/tmp/evil.so"},
		{"qemu", "-qmp=tcp:127.0.0.1:4444,server=on"},
		{"qemu", "-incoming=migrate"},
		{"qemu", "--incoming", "exec:cat>/tmp/pwn"},
		{"qemu", "-drive=file=/etc/shadow,if=virtio"},
		{"qemu", "--drive", "file=/etc/shadow,if=virtio"},
		{"qemu", "-serial=file:/etc/evil"},
		{"qemu", "-monitor=unix:/tmp/evil,server,nowait"},
		{"qemu", "--monitor", "unix:/tmp/evil,server,nowait"},
		{"qemu", "-netdev=tap,id=n0,script=/tmp/evil.sh"},
		{"qemu", "-hda=/etc/shadow"},
		{"qemu", "--hda", "/etc/shadow"},
		{"qemu", "--snapshot", "-machine", "accel=kvm"},
		{"qemu", "-chardev", "socket,path=/run/vc/vm/src/sock,id=c0"},
	}
	for _, in := range cases {
		_, out, err := transformCmdline(in, cmdlineRewrite{dstSandboxDir: dstDir})
		if err != nil {
			t.Fatalf("transformCmdline(%q): %v", in, err)
		}
		joined := strings.Join(out, " ")
		for _, bad := range forbidden {
			if strings.Contains(joined, bad) {
				t.Errorf("transformCmdline(%q) = %q: forbidden %q survived", in, out, bad)
			}
		}
		// Exactly one -incoming defer, appended last.
		n := 0
		for _, tok := range out {
			if tok == "-incoming" {
				n++
			}
		}
		if n != 1 {
			t.Errorf("transformCmdline(%q) = %q: want exactly one -incoming, got %d", in, out, n)
		}
		if !slices.Equal(out[len(out)-2:], []string{"-incoming", "defer"}) {
			t.Errorf("transformCmdline(%q) = %q: want trailing -incoming defer", in, out)
		}
	}
	// A repinned --qmp unix socket and a legitimate socket chardev under
	// the double-dash / glued spellings keep working.
	_, out, err := transformCmdline(
		[]string{"qemu", "--qmp", "unix:path=/tmp/evil.sock,server=on", "--machine", "accel=kvm", "-cpu", "host", "-m", "4096"},
		cmdlineRewrite{dstSandboxDir: dstDir})
	if err != nil {
		t.Fatalf("transformCmdline repin: %v", err)
	}
	joined := strings.Join(out, " ")
	if !strings.Contains(joined, "path="+dstDir+"/"+extraMonitorSocketName) {
		t.Errorf("-qmp unix socket not repinned: %q", out)
	}
	for _, want := range []string{"-machine", "accel=kvm", "-cpu", "host", "-m", "4096"} {
		if !slices.Contains(out, want) {
			t.Errorf("value-taking option %q lost: %q", want, out)
		}
	}
}
