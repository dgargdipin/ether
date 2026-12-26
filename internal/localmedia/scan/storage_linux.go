package scan

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/datafs"
)

func storageFor(dir *os.File) storage {
	info, m, err := datafs.InspectMount(dir)
	if err != nil {
		return storage{}
	}
	s := storage{network: info.Class == datafs.Network}
	s.volatile = s.network || virtualFilesystem(info.Type)
	s.hostShared = !s.network && hostSharedFilesystem(info.Type)
	if s.volatile && m.Source != "" {
		s.id = storageID("mount", m.Type, m.Source, m.Root)
	} else if uuid := filesystemUUID(m.Source); uuid != "" {
		s.id = storageID("uuid", uuid)
	} else if m.Type == "zfs" && m.Source != "" {
		s.id = storageID("mount", m.Type, m.Source)
	}
	return s
}

// /dev/disk/by-uuid is optional in containers. Resolve the mount source
// because the kernel may report an alias such as /dev/mapper/media.
func filesystemUUID(source string) string {
	if !strings.HasPrefix(source, "/dev/") {
		return ""
	}
	device, err := filepath.EvalSymlinks(source)
	if err != nil {
		return ""
	}
	const byUUID = "/dev/disk/by-uuid"
	entries, err := os.ReadDir(byUUID)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		link := filepath.Join(byUUID, entry.Name())
		if target, err := filepath.EvalSymlinks(link); err == nil && target == device {
			return entry.Name()
		}
	}
	return ""
}
