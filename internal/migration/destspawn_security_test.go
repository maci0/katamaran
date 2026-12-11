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

func TestTransformCmdline_DropsUnsafeReplayOptions(t *testing.T) {
	args := []string{"/opt/kata/bin/qemu-system-x86_64",
		"-pflash", "file=/etc/shadow,format=raw,readonly=on", "-pflash", "file=/opt/kata/share/OVMF.fd,format=raw",
		"-blockdev", "driver=file,node-name=f0,filename=/etc/shadow", "-blockdev", "driver=file,node-name=f1,filename=/opt/kata/disk.img",
		"-D", "/etc/cron.d/pwn", "-trace", "events=/tmp/x,file=/tmp/y", "-vnc", ":0", "-display", "vnc=:0",
		"-gdb", "gdb:tcp::1234", "-s",
		"-chardev", "udp,id=u,host=10.0.0.1,port=9999", "-chardev", "pty,id=p", "-chardev", "pipe,id=pp,path=/tmp/x",
		"-chardev", "socket,id=ok,path=/run/vc/vm/src/vhost-fs.sock", "-chardev", "socket,id=tcp,host=0.0.0.0,port=4444",
		"-chardev", "socket,id=mixed,path=/run/vc/vm/src/vhost-fs.sock,host=0.0.0.0,port=9999,server=on",
		"-serial", "chardev:c0", "-serial", "telnet:0.0.0.0:4444", "-serial", "mon:telnet:0.0.0.0:4444",
		"-nic", "tap,id=n0,script=/tmp/evil.sh", "-machine", "accel=kvm,file=/etc/shadow"}
	_, out, err := transformCmdline(args, cmdlineRewrite{srcSandboxDir: "/run/vc/vm/src", dstSandboxDir: "/run/vc/vm/dst"})
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Join(out, " ")
	for _, bad := range []string{"/etc/shadow", "/etc/cron.d/pwn", "vnc=:0", "gdb:tcp", "10.0.0.1", "telnet:0.0.0.0", "/tmp/evil.sh", "pty,id=p", "pipe,id=pp", "host=0.0.0.0"} {
		if strings.Contains(j, bad) {
			t.Errorf("LEAK %s in %s", bad, j)
		}
	}
	for _, good := range []string{"file=/opt/kata/share/OVMF.fd", "filename=/opt/kata/disk.img", "socket,id=ok,path=/run/vc/vm/dst/vhost-fs.sock", "chardev:c0", "script=no"} {
		if !strings.Contains(j, good) {
			t.Errorf("legitimate replay arg %q missing from %s", good, j)
		}
	}
}
