//go:build darwin || freebsd || openbsd || netbsd || dragonfly

package scan

func bsdStorage(name, source string, network bool) storage {
	s := storage{network: network, volatile: network || virtualFilesystem(name)}
	if source != "" && (s.volatile || name == "zfs") {
		s.id = storageID("mount", name, source)
	}
	return s
}
