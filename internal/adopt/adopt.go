// Package adopt defines the sandbox-adoption contract shared by the three
// components that participate in it:
//
//   - internal/migration re-parents the surviving destination QEMU into
//     CgroupRoot/<sandboxID> so it outlives the dest Job's container
//     (Approach E step 1).
//   - internal/controller stamps SandboxIDAnnotation on the adoption Pod,
//     pinning which surviving sandbox that Pod adopts.
//   - cmd/containerd-shim-katamaran-adopted-v2 reads the annotation from the
//     Pod's OCI bundle config.json and adopts the QEMU found under
//     CgroupRoot/<sandboxID>.
//
// These values are on-disk/wire contracts across separate binaries: they are
// defined here exactly once and must not be redefined locally. See
// docs/ROADMAP.md "Kata Sandbox Adoption -> Approach E" for design context.
package adopt

import "strings"

const (
	// CgroupRoot is the host cgroup directory where surviveContainerExit
	// moves the migrated QEMU (plus its KVM helper threads). The adopted
	// shim looks up surviving QEMUs under this path. Requires the host
	// cgroup root mounted into the containers at /sys (cgroup v2 unified
	// hierarchy).
	CgroupRoot = "/sys/fs/cgroup/katamaran-adopted"

	// SandboxIDAnnotation is the Pod annotation the controller sets to tell
	// the adopted shim which sandbox id under CgroupRoot to adopt. The shim
	// reads it from the pod's OCI bundle config.json.
	SandboxIDAnnotation = "katamaran.io/adopted-sandbox-id"

	// DefaultSandboxID is the well-known sandbox id used when no explicit id
	// exists: the cmdline-replay flow defaults the synthetic dest sandbox to
	// it, and the controller stamps it as the annotation value so the shim's
	// default matches what actually ran.
	DefaultSandboxID = "katamaran-dest"
)

// ValidSandboxID reports whether id is a single safe path component:
// non-empty, not "."/"..", no separators or traversal, and only
// [A-Za-z0-9._-]. This is the one definition every consumer of a sandbox
// id must share: the dest replay writer (filepath.Join under the sandbox
// root), the cgroup re-parent step, and the adopted shim's reader. A
// second, looser copy in any one of them lets an id that passes there
// escape the root when another component joins it (e.g. SandboxID
// "../evil" or "a/b" from a --sandbox flag, or a non-ASCII/NFD spelling
// that a filesystem normalizes differently than the reader expects).
// Length is in bytes: ids are ASCII by the allowlist, so bytes == chars.
func ValidSandboxID(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 253 || strings.Contains(id, "..") || strings.ContainsRune(id, '/') || strings.ContainsRune(id, '\\') {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-':
		default:
			return false
		}
	}
	return true
}
