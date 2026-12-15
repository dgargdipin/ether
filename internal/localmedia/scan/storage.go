package scan

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// storage describes a library's mount. A transient volume number is only
// useful on filesystems where the OS doesn't assign it anew on each mount.
type storage struct {
	id       string
	network  bool
	volatile bool
}

// Only persist the digest. SMB mount sources can include account names.
func storageID(kind string, fields ...string) string {
	return fmt.Sprintf("%s:%x", kind, sha256.Sum256([]byte(strings.Join(fields, "\x00"))))
}

func virtualFilesystem(name string) bool {
	switch name {
	case "overlay", "overlayfs", "unionfs", "aufs", "nullfs", "tmpfs", "ramfs",
		"9p", "virtiofs", "fakeowner", "grpcfuse", "macfuse", "osxfuse", "osxfs":
		return true
	default:
		return strings.HasPrefix(name, "fuse")
	}
}
