//go:build !unix

package migration

import (
	"fmt"
	"os"
)

// openNoFollow is the !unix stub. Katamaran's runtime claim is
// linux/amd64 + linux/arm64 (release.yml); on Windows (dev-host builds
// only) there is no O_NOFOLLOW, so refuse rather than silently follow
// a symlink the caller meant to reject. Migration itself needs Linux
// (setns, /proc, ip/tc), so no supported path reaches this stub.
func openNoFollow(path string) (*os.File, error) {
	return nil, fmt.Errorf("open %s: O_NOFOLLOW unsupported on this platform", path)
}
