package datafs

import (
	"bufio"
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// mountinfoPath is read to name the filesystem a data folder is on.
var mountinfoPath = "/proc/self/mountinfo"

// mountType is the type (fuse.shfs, nfs4, ...) of the mount
// holding dir, from the longest mount point that contains it; "" if unknown.
func mountType(dir string) string {
	return mountAt(dir, 0).Type
}

// Mount describes the backing filesystem and the part exposed by a bind mount.
type Mount struct {
	Type   string
	Source string
	Root   string
}

// InspectMount uses the open directory to identify the visible mount even
// when several mounts are stacked at the same path.
func InspectMount(dir *os.File) (Info, Mount, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &st); err != nil {
		return Info{}, Mount{}, err
	}
	var mountID uint64
	var sx unix.Statx_t
	if err := unix.Statx(int(dir.Fd()), "", unix.AT_EMPTY_PATH|unix.AT_STATX_DONT_SYNC, unix.STATX_MNT_ID, &sx); err == nil && sx.Mask&unix.STATX_MNT_ID != 0 {
		mountID = sx.Mnt_id
	}
	mount := mountAt(dir.Name(), mountID)
	magic := uint64(st.Type) & 0xffffffff
	info := Info{Path: dir.Name(), Type: displayName(mount.Type, magic), Class: classify(mount.Type, magic),
		Kind: "0x" + strconv.FormatUint(magic, 16)}
	return info, mount, nil
}

func mountAt(dir string, id uint64) Mount {
	var abs string
	if id == 0 {
		var err error
		abs, err = filepath.Abs(dir)
		if err != nil {
			return Mount{}
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
	}
	var mountID string
	if id != 0 {
		mountID = strconv.FormatUint(id, 10)
	}
	f, err := os.Open(mountinfoPath)
	if err != nil {
		return Mount{}
	}
	defer f.Close()
	best := -1
	var mount Mount
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		// 36 35 98:0 /root /mnt/point rw,noatime shared:1 - ext4 /dev/sda1 rw
		pre, post, ok := strings.Cut(sc.Text(), " - ")
		fields := strings.Fields(pre)
		after := strings.Fields(post)
		if !ok || len(fields) < 5 || len(after) < 2 {
			continue
		}
		if mountID != "" {
			if fields[0] == mountID {
				return Mount{after[0], unescapeMountinfo(after[1]), unescapeMountinfo(fields[3])}
			}
			continue
		}
		mnt := unescapeMountinfo(fields[4])
		if !(abs == mnt || mnt == "/" || strings.HasPrefix(abs, strings.TrimSuffix(mnt, "/")+"/")) {
			continue
		}
		if len(mnt) >= best {
			best = len(mnt)
			mount = Mount{after[0], unescapeMountinfo(after[1]), unescapeMountinfo(fields[3])}
		}
	}
	return mount
}

// MountPoints returns non-root mount points, deepest first.
func MountPoints() []string {
	f, err := os.Open(mountinfoPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	var points []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		pre, _, ok := strings.Cut(sc.Text(), " - ")
		fields := strings.Fields(pre)
		if ok && len(fields) >= 5 {
			if mount := unescapeMountinfo(fields[4]); mount != "/" {
				points = append(points, mount)
			}
		}
	}
	slices.SortFunc(points, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return points
}

// unescapeMountinfo decodes the octal escapes (\040 for a space) the kernel
// writes in mountinfo paths.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			n := 0
			valid := true
			for _, c := range s[i+1 : i+4] {
				if c < '0' || c > '7' {
					valid = false
					break
				}
				n = n*8 + int(c-'0')
			}
			if valid {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
