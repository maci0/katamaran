package migration

import (
	"os"
	"path/filepath"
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

// TestExtractNvdimmPath_RejectsIntermediateSymlinkEscape pins the same
// resolvedWithinRoot contract isAllowedCapturedPath enforces: a symlink
// planted under an allowed root pointing outside it must not let the
// nvdimm extractor name a host file outside the root. openNoFollow only
// refuses a symlink final component, so without this check an
// intermediate link would traverse.
func TestExtractNvdimmPath_RejectsIntermediateSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.img"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	prevPrefixes := nvdimmPathAllowedPrefixes
	nvdimmPathAllowedPrefixes = append(append([]string(nil), prevPrefixes...), root)
	t.Cleanup(func() { nvdimmPathAllowedPrefixes = prevPrefixes })
	escape := filepath.Join(root, "link", "secret.img")
	if p := extractNvdimmPath([]string{"memory-backend-file,id=nv,mem-path=" + escape + ",size=512M"}); p != "" {
		t.Errorf("extractNvdimmPath accepted intermediate-symlink escape %q, want empty", p)
	}
	inside := filepath.Join(root, "img")
	if err := os.WriteFile(inside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p := extractNvdimmPath([]string{"memory-backend-file,id=nv,mem-path=" + inside + ",size=512M"}); p != inside {
		t.Errorf("extractNvdimmPath = %q, want %q", p, inside)
	}
	if isAllowedCapturedPath(escape) {
		t.Errorf("isAllowedCapturedPath accepted intermediate-symlink escape %q", escape)
	}
}
