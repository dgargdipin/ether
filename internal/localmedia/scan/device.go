package scan

import (
	"fmt"
	"os"
	"strings"
	"sync"
)

// DeviceClass bounds how much concurrent I/O a device tolerates.
type DeviceClass uint8

const (
	ClassUnknown DeviceClass = iota
	ClassRotational
	ClassSSD
	ClassNetwork
)

// Limit returns the concurrent stat/readdir budget for the class:
// spinning disk ~2, SSD ~8, network ~4, unknown 2.
func (c DeviceClass) Limit() int {
	switch c {
	case ClassSSD:
		return 8
	case ClassNetwork:
		return 4
	default:
		return 2
	}
}

// volumeID is the legacy root identity and the fallback for local disks.
func volumeID(path string, info os.FileInfo) string {
	k := fileKeyOf(path, info)
	if k.Volume == 0 {
		return ""
	}
	return fmt.Sprintf("vol:%d", k.Volume)
}

// deviceLimiter bounds concurrent I/O per physical device. The walk is
// sequential today, so it never blocks; it is the budget wave-2 parallel
// stat workers must take from.
type deviceLimiter struct {
	mu   sync.Mutex
	sems map[string]chan struct{}
}

func (s *Scanner) acquire(device string, class DeviceClass) func() {
	l := &s.limiter
	l.mu.Lock()
	if l.sems == nil {
		l.sems = make(map[string]chan struct{})
	}
	sem, ok := l.sems[device]
	if !ok {
		sem = make(chan struct{}, class.Limit())
		l.sems[device] = sem
	}
	l.mu.Unlock()
	sem <- struct{}{}
	return func() { <-sem }
}

// LimitFor reports the I/O budget for a root's device.
func (s *Scanner) LimitFor(rootID string) int {
	r, ok := s.root(rootID)
	if !ok {
		return ClassUnknown.Limit()
	}
	st, online := s.rootOnline(r, RootRecord{}, false)
	if !online {
		return ClassUnknown.Limit()
	}
	if st.Network {
		return ClassNetwork.Limit()
	}
	return deviceClassFor(r.Path).Limit()
}

// windowsLongPath adds the \\?\ prefix so Windows API paths past MAX_PATH
// open. UNC paths become \\?\UNC\server\share. Relative paths are left alone
// because Win32 disables normalization once \\?\ is prepended.
func windowsLongPath(p string) string {
	if len(p) < 248 {
		return p
	}
	p = strings.ReplaceAll(p, "/", `\`)
	switch {
	case strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`):
		return p
	case strings.HasPrefix(p, `\\`):
		return `\\?\UNC\` + p[2:]
	case len(p) >= 3 && p[1] == ':' && p[2] == '\\':
		return `\\?\` + p
	default:
		return p
	}
}

// linuxDevMajorMinor decodes Linux 64-bit dev_t per sysmacros.h.
func linuxDevMajorMinor(dev uint64) (major, minor uint64) {
	major = ((dev >> 8) & 0xfff) | ((dev >> 32) &^ 0xfff)
	minor = (dev & 0xff) | ((dev >> 12) & 0xffffff00)
	return major, minor
}
