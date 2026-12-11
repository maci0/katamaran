package migration

import (
	"strings"
	"testing"
)

// TestTransformCmdline_DropsAlternateSpellings pins the alternate QEMU
// spellings that reach the same sinks as -drive file=/-plugin: disk-image
// shorthands (-hda), the plugin loader, -blockdev host_device driver,
// audiodev out.filename=, and bare absolute positionals.
func TestTransformCmdline_DropsAlternateSpellings(t *testing.T) {
	args := []string{"/opt/kata/bin/qemu-system-x86_64",
		"-hda", "/etc/shadow", "-cdrom", "/dev/sr0",
		"-plugin", "/tmp/evil.so",
		"-blockdev", "driver=host_device,node-name=d0,filename=/dev/sda",
		"-audiodev", "coreaudio,id=a0,out.filename=/tmp/evil.wav",
		"-incoming", "migrate;exec:cat /etc/shadow",
		"/etc/shadow",
		"-name", "guest"}
	_, out, err := transformCmdline(args, cmdlineRewrite{dstSandboxDir: "/run/vc/vm/dst"})
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Join(out, " ")
	for _, bad := range []string{"/etc/shadow", "/dev/sr0", "/tmp/evil.so", "host_device", "/dev/sda", "/tmp/evil.wav", "exec:cat", "-hda", "-plugin", "-cdrom"} {
		if strings.Contains(j, bad) {
			t.Errorf("LEAK %s in replayed cmdline %s", bad, j)
		}
	}
	if !strings.Contains(j, "-incoming defer") {
		t.Errorf("dest must wait in -incoming defer, got %s", j)
	}
	if !strings.Contains(j, "guest") {
		t.Errorf("legitimate -name guest must survive, got %s", j)
	}
}
