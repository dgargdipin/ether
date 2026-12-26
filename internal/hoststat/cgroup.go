package hoststat

import (
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

var mountPathUnescaper = strings.NewReplacer(
	`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`,
)

// memoryGroups walks the process's memory hierarchy up to each visible mount root.
func memoryGroups(root string) []cacheMemoryGroup {
	levels, _ := controllerLevels(root, "memory")
	groups := make([]cacheMemoryGroup, 0, len(levels))
	for _, level := range levels {
		group := cacheMemoryGroup{dir: level.dir, limit: "memory.max", current: "memory.current"}
		if level.v1 {
			group.limit, group.current = "memory.limit_in_bytes", "memory.usage_in_bytes"
		}
		if _, err := os.Stat(filepath.Join(group.dir, group.limit)); err == nil {
			groups = append(groups, group)
		}
	}
	return groups
}

// cgroupLevel is one directory between the process's own cgroup and the
// mount root of its hierarchy.
type cgroupLevel struct {
	dir string
	v1  bool
	top bool // the mount root
}

// controllerLevels lists the process's cgroups for one controller, from its
// own group up to each visible mount root, on v2, v1 and hybrid hosts. The
// mount root can itself be a delegated cgroup under Docker or systemd. A v1
// controller may share its mount with others ("cpu,cpuacct"). resolved is
// false when a hierarchy the process belongs to could not be located, so a
// limit may exist that these levels do not show.
func controllerLevels(root, controller string) (levels []cgroupLevel, resolved bool) {
	if root == "" {
		if runtime.GOOS != "linux" {
			return nil, true
		}
		root = "/"
	}
	var v2Path, v1Path string
	b, memberErr := os.ReadFile(filepath.Join(root, "proc/self/cgroup"))
	for line := range strings.SplitSeq(string(b), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 {
			continue
		}
		switch {
		case fields[0] == "0" && fields[1] == "":
			v2Path = fields[2]
		case slices.Contains(strings.Split(fields[1], ","), controller):
			v1Path = fields[2]
		}
	}

	add := func(v1 bool, mount, mountRoot, member string) bool {
		if strings.HasPrefix(member, "/..") {
			return false // outside this cgroup namespace
		}
		// Paths reported by procfs follow Linux rules even when read from a
		// fixture on another OS. Convert to native paths only for file access.
		mount = path.Clean("/" + mount)
		mountRoot = path.Clean("/" + mountRoot)
		memberPath := path.Clean("/" + member)
		prefix := strings.TrimSuffix(mountRoot, "/") + "/"
		relative, underRoot := strings.CutPrefix(memberPath, prefix)
		if memberPath == mountRoot || member == "/" {
			// A private cgroup namespace can report "/" for a mount
			// whose root is shown with its host-side path.
			relative = ""
		} else if !underRoot {
			return false
		}
		for dir := path.Join(mount, relative); ; dir = path.Dir(dir) {
			nativeDir, err := filepath.Localize(strings.TrimPrefix(dir, "/"))
			if dir == "/" {
				nativeDir, err = ".", nil
			}
			if err == nil {
				level := cgroupLevel{dir: filepath.Join(root, nativeDir), v1: v1, top: dir == mount}
				if !slices.Contains(levels, level) {
					levels = append(levels, level)
				}
			}
			if dir == mount {
				return true
			}
		}
	}
	info, mountErr := os.ReadFile(filepath.Join(root, "proc/self/mountinfo"))
	var v2Mounted, v1Mounted, v2Found, v1Found bool
	for line := range strings.SplitSeq(string(info), "\n") {
		before, after, ok := strings.Cut(line, " - ")
		fields, fs := strings.Fields(before), strings.Fields(after)
		if !ok || len(fields) < 5 || len(fs) < 3 {
			continue
		}
		mountRoot := mountPathUnescaper.Replace(fields[3])
		mount := mountPathUnescaper.Replace(fields[4])
		switch {
		case fs[0] == "cgroup2" && v2Path != "":
			v2Found = add(false, mount, mountRoot, v2Path) || v2Found
			v2Mounted = true
		case fs[0] == "cgroup" && v1Path != "" && slices.Contains(strings.Split(fs[2], ","), controller):
			v1Found = add(true, mount, mountRoot, v1Path) || v1Found
			v1Mounted = true
		}
	}
	// Conventional mounts also work when procfs is unavailable.
	if !v2Mounted && (len(b) == 0 || v2Path != "") {
		add(false, "/sys/fs/cgroup", "/", v2Path)
	}
	if !v1Mounted && (len(b) == 0 || v1Path != "") {
		add(true, "/sys/fs/cgroup/"+controller, "/", v1Path)
	}
	resolved = memberErr == nil && mountErr == nil && (v2Path == "" || v2Found) && (v1Path == "" || v1Found)
	return levels, resolved
}
