package migration

import (
	"strings"
	"testing"
)

// TestTransformCmdline_DropsSiblingPrefixPaths pins the boundary-safe
// meaning of the Kata-root allowlists: a path under a sibling directory
// whose name merely extends an allowed root's name ("/opt/kata-evil/…",
// "/run/vc/vm-evil/…", or a dest-sandbox sibling when the dest sandbox
// dir sits outside the Kata roots) is outside every allowlisted tree
// and must be dropped like /etc/shadow. The allowlists are directories;
// hasPathPrefix exists precisely so one tree's name cannot borrow
// another's prefix. (Any sandbox under /run/vc/vm/ itself stays allowed:
// that root is deliberately on the list.)
func TestTransformCmdline_DropsSiblingPrefixPaths(t *testing.T) {
	const dstDir = "/srv/dst-sandbox"
	args := []string{"/opt/kata/bin/qemu-system-x86_64",
		"-drive", "file=/opt/kata-evil/disk.img,if=none",
		"-pflash", "file=/run/vc/vm-evil/OVMF.fd,format=raw",
		"-chardev", "socket,id=c0,path=" + dstDir + "-evil/sock",
		"-object", "memory-backend-file,id=nv,mem-path=/var/lib/kata-evil/nvdimm.img,size=512M",
		"-drive", "file=/opt/kata/share/ok.img,if=none",
		"-chardev", "socket,id=ok,path=" + dstDir + "/sock"}
	_, out, err := transformCmdline(args, cmdlineRewrite{srcSandboxDir: "/run/vc/vm/src", dstSandboxDir: dstDir})
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Join(out, " ")
	for _, bad := range []string{"/opt/kata-evil/disk.img", "/run/vc/vm-evil/OVMF.fd", dstDir + "-evil/sock", "/var/lib/kata-evil/nvdimm.img"} {
		if strings.Contains(j, bad) {
			t.Errorf("LEAK sibling-prefix path %s in %s", bad, j)
		}
	}
	for _, good := range []string{"file=/opt/kata/share/ok.img", "path=" + dstDir + "/sock"} {
		if !strings.Contains(j, good) {
			t.Errorf("legitimate replay arg %q missing from %s", good, j)
		}
	}
	// The nvdimm extractor shares the allowlist and must refuse the
	// sibling tree too, or the writable-copy step reads it from the host.
	if p := extractNvdimmPath([]string{"memory-backend-file,id=nv,mem-path=/var/lib/kata-evil/nvdimm.img,size=512M"}); p != "" {
		t.Errorf("extractNvdimmPath accepted sibling-prefix path %q, want \"\"", p)
	}
}
