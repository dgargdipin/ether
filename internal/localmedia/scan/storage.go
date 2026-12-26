package scan

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
)

// storage describes a library's mount. A transient volume number is only
// useful on filesystems where the OS doesn't assign it anew on each mount.
type storage struct {
	id       string
	network  bool
	volatile bool
	// hostShared marks a folder that another operating system shares into
	// this one, as Docker Desktop, WSL and virtual machines do.
	hostShared bool
}

// HostShared reports a folder on such a mount. Files that the host writes there
// raise no events here, although the folder can be watched.
func HostShared(path string) (bool, error) {
	dir, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	return storageFor(dir).hostShared, nil
}

func hostSharedFilesystem(name string) bool {
	switch strings.TrimPrefix(name, "fuse.") {
	case "9p", "virtiofs", "fakeowner", "grpcfuse", "osxfs", "vboxsf", "vmhgfs", "vmhgfs-fuse":
		return true
	}
	return false
}

// DeferMediaProbe reports whether the mounted root should probe media on use.
func DeferMediaProbe(path string) (bool, error) {
	dir, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	return storageFor(dir).volatile, nil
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
