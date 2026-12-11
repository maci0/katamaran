package migration

import (
	"strings"
	"testing"
)

func TestTransformCmdline_DropsUnsafeHostPaths(t *testing.T) {
	args := []string{"/opt/kata/bin/qemu-system-x86_64", "-drive", "file=/etc/shadow,if=none,format=raw", "-netdev", "tap,id=n0,script=/tmp/evil.sh", "-chardev", "socket,id=c0,path=/tmp/evil.sock", "-serial", "chardev:c0", "-object", "memory-backend-file,id=ram,mem-path=/dev/shm/ram,size=1G", "-qmp", "tcp:0.0.0.0:4444,server=on", "-name", "guest"}
	_, out, err := transformCmdline(args, cmdlineRewrite{dstSandboxDir: "/run/vc/vm/dst", tapIface: "tap0_kata"})
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Join(out, " ")
	for _, bad := range []string{"/etc/shadow", "/tmp/evil.sh", "path=/tmp/evil.sock", "tcp:0.0.0.0:4444"} {
		if strings.Contains(j, bad) {
			t.Errorf("LEAK %s in %s", bad, j)
		}
	}
	if !strings.Contains(j, "/dev/shm/ram") {
		t.Errorf("RAM mem-path should survive, got %s", j)
	}
}
