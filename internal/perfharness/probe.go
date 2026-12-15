package perfharness

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type resourceCounters uint8

const (
	counterCPU resourceCounters = 1 << iota
	counterRead
	counterWrite
	allCounters = counterCPU | counterRead | counterWrite
)

// Usage is a server's cumulative resource counters at one instant.
type Usage struct {
	CPU        time.Duration // user + system CPU time
	ReadBytes  int64         // bytes read from block devices
	WriteBytes int64         // bytes written to block devices
	// When a probe reports individual validity, an error can still leave
	// some counters usable. Older probes supply all counters on success.
	known bool
	valid resourceCounters
}

// Sub is u minus an earlier sample.
func (u Usage) Sub(earlier Usage) Usage {
	d := Usage{
		CPU: u.CPU - earlier.CPU, ReadBytes: u.ReadBytes - earlier.ReadBytes,
		WriteBytes: u.WriteBytes - earlier.WriteBytes,
		known:      true, valid: u.counters(nil) & earlier.counters(nil),
	}
	if d.CPU < 0 {
		d.valid &^= counterCPU
	}
	if d.ReadBytes < 0 {
		d.valid &^= counterRead
	}
	if d.WriteBytes < 0 {
		d.valid &^= counterWrite
	}
	return d
}

func (u Usage) counters(err error) resourceCounters {
	if u.known {
		return u.valid
	}
	if err != nil {
		return 0
	}
	return allCounters
}

// Probe samples a measured server's resource counters, so a sequential
// replay can charge each request with the CPU and disk work the server did
// while answering it.
type Probe interface {
	Sample() (Usage, error)
}

// CgroupProbe reads a cgroup v2 directory: cpu.stat's usage_usec (every
// process in the group, microsecond resolution) and io.stat's rbytes and
// wbytes summed over devices. Block IO counts only what missed the page
// cache; writes are charged when the kernel writes them back, which may be
// after the request that dirtied them.
type CgroupProbe struct{ Dir string }

func (p CgroupProbe) Sample() (Usage, error) {
	u := Usage{known: true}
	var sampleErr error
	cpu, err := os.ReadFile(filepath.Join(p.Dir, "cpu.stat"))
	if err != nil {
		sampleErr = err
	} else {
		sampleErr = errors.New("cpu.stat: missing usage_usec")
		for line := range strings.SplitSeq(string(cpu), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 || fields[0] != "usage_usec" {
				continue
			}
			sampleErr = errors.New("cpu.stat: invalid usage_usec")
			if len(fields) == 2 {
				n, err := strconv.ParseInt(fields[1], 10, 64)
				if err == nil && n >= 0 && n <= math.MaxInt64/int64(time.Microsecond) {
					u.CPU = time.Duration(n) * time.Microsecond
					u.valid |= counterCPU
					sampleErr = nil
				}
			}
			break
		}
	}

	data, err := os.ReadFile(filepath.Join(p.Dir, "io.stat"))
	if errors.Is(err, os.ErrNotExist) {
		return u, sampleErr // controller unavailable
	}
	if err != nil {
		return u, errors.Join(sampleErr, err)
	}
	// An empty io.stat is a valid observation of zero block-device work.
	u.valid |= counterRead | counterWrite
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 {
			continue
		}
		var seen resourceCounters
		for _, field := range fields[1:] {
			key, value, _ := strings.Cut(field, "=")
			var counter resourceCounters
			var total *int64
			switch key {
			case "rbytes":
				counter, total = counterRead, &u.ReadBytes
			case "wbytes":
				counter, total = counterWrite, &u.WriteBytes
			default:
				continue
			}
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 || n > math.MaxInt64-*total || seen&counter != 0 {
				u.valid &^= counter
				sampleErr = errors.Join(sampleErr, fmt.Errorf("io.stat: invalid %s", key))
			} else {
				*total += n
			}
			seen |= counter
		}
		if missing := (counterRead | counterWrite) &^ seen; missing != 0 {
			u.valid &^= missing
			sampleErr = errors.Join(sampleErr, errors.New("io.stat: missing byte counter"))
		}
	}
	if err := sc.Err(); err != nil {
		u.valid &^= counterRead | counterWrite
		sampleErr = errors.Join(sampleErr, err)
	}
	return u, sampleErr
}

// CgroupMemory reads a cgroup's memory.current and memory.peak (0 when
// unavailable).
func CgroupMemory(dir string) (current, peak int64) {
	read := func(name string) int64 {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return 0
		}
		n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		return n
	}
	return read("memory.current"), read("memory.peak")
}

// DockerCgroup is the cgroup v2 directory of a running container under the
// systemd cgroup driver, or under the cgroupfs driver as a fallback.
func DockerCgroup(containerID string) (string, error) {
	for _, dir := range []string{
		"/sys/fs/cgroup/system.slice/docker-" + containerID + ".scope",
		"/sys/fs/cgroup/docker/" + containerID,
	} {
		if _, err := os.Stat(filepath.Join(dir, "cpu.stat")); err == nil {
			return dir, nil
		}
	}
	return "", fmt.Errorf("no cgroup for container %.12s", containerID)
}
