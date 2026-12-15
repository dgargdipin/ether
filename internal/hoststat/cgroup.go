package hoststat

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Follow the process cgroup to catch limits below the mount root, including
// tighter ancestor limits shared with sibling processes. A private Docker
// cgroup namespace exposes its own limit at the root of the mount instead.
func memoryGroups(root string) []cacheMemoryGroup {
	if root == "" {
		if runtime.GOOS != "linux" {
			return nil
		}
		root = "/"
	}
	mount := filepath.Join(root, "sys/fs/cgroup")
	v2 := cacheMemoryGroup{dir: mount, limit: "memory.max", current: "memory.current"}
	v1 := cacheMemoryGroup{dir: filepath.Join(mount, "memory"), limit: "memory.limit_in_bytes", current: "memory.usage_in_bytes"}
	groups := make([]cacheMemoryGroup, 0, 4)
	add := func(group cacheMemoryGroup, path string) {
		for dir := filepath.Join(group.dir, filepath.Clean("/"+path)); ; dir = filepath.Dir(dir) {
			entry := group
			entry.dir = dir
			if _, err := os.Stat(filepath.Join(dir, group.limit)); err == nil && !slices.Contains(groups, entry) {
				groups = append(groups, entry)
			}
			if dir == group.dir {
				break
			}
		}
	}
	b, _ := os.ReadFile(filepath.Join(root, "proc/self/cgroup"))
	for line := range strings.SplitSeq(string(b), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 {
			continue
		}
		switch {
		case fields[0] == "0" && fields[1] == "":
			add(v2, fields[2])
		case slices.Contains(strings.Split(fields[1], ","), "memory"):
			add(v1, fields[2])
		}
	}
	add(v2, "")
	add(v1, "")
	return groups
}
