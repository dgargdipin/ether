package hoststat

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func cpuFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestReadCPUAllowance(t *testing.T) {
	const (
		v2Mount = "30 24 0:26 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n"
		v1Mount = "31 24 0:27 / /sys/fs/cgroup/cpu,cpuacct rw - cgroup cgroup rw,cpu,cpuacct\n"
		sixteen = "Name:\tether\nCpus_allowed_list:\t0-15\n"
	)
	for _, tc := range []struct {
		name     string
		files    map[string]string
		want     float64
		complete bool
	}{
		{"v2 controller not enabled", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "0::/app\n", "proc/self/mountinfo": v2Mount,
			"sys/fs/cgroup/cgroup.controllers": "cpu memory\n", "sys/fs/cgroup/app/cgroup.controllers": "memory\n"}, 16, true},
		{"split affinity", map[string]string{
			"proc/self/status": "Cpus_allowed_list:\t0-2,8,10-11\n", "proc/self/cgroup": "0::/\n", "proc/self/mountinfo": v2Mount,
			"sys/fs/cgroup/cpu.max": "max 100000\n"}, 6, true},
		{"v2 container namespace", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "0::/\n", "proc/self/mountinfo": v2Mount,
			"sys/fs/cgroup/cpu.max": "150000 100000\n"}, 1.5, true},
		{"v2 tighter parent", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "0::/pod/app\n", "proc/self/mountinfo": v2Mount, "sys/fs/cgroup/cgroup.controllers": "cpu\n",
			"sys/fs/cgroup/pod/cpu.max": "200000 100000\n", "sys/fs/cgroup/pod/app/cpu.max": "max 100000\n"}, 2, true},
		{"v2 tighter child", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "0::/pod/app\n", "proc/self/mountinfo": v2Mount, "sys/fs/cgroup/cgroup.controllers": "cpu\n",
			"sys/fs/cgroup/pod/cpu.max": "800000 100000\n", "sys/fs/cgroup/pod/app/cpu.max": "400000 100000\n"}, 4, true},
		{"v2 delegated mount", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "0::/system.slice/ether.service\n",
			"proc/self/mountinfo":                                      "30 24 0:26 /system.slice /sys/fs/delegated rw - cgroup2 cgroup rw\n",
			"sys/fs/delegated/cpu.max":                                 "300000 100000\n",
			"sys/fs/delegated/ether.service/cpu.max":                   "max 100000\n",
			"sys/fs/cgroup/system.slice/ether.service/ignored/cpu.max": "100000 100000\n"}, 3, true},
		{"v1 nested under cpu,cpuacct", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "4:cpu,cpuacct:/docker/a\n", "proc/self/mountinfo": v1Mount,
			"sys/fs/cgroup/cpu,cpuacct/docker/cpu.cfs_quota_us": "300000\n", "sys/fs/cgroup/cpu,cpuacct/docker/cpu.cfs_period_us": "100000\n",
			"sys/fs/cgroup/cpu,cpuacct/docker/a/cpu.cfs_quota_us": "-1\n", "sys/fs/cgroup/cpu,cpuacct/docker/a/cpu.cfs_period_us": "100000\n"}, 3, true},
		{"hybrid uses the v1 quota", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "4:cpu,cpuacct:/a\n0::/a\n", "proc/self/mountinfo": v2Mount + v1Mount,
			"sys/fs/cgroup/cgroup.controllers": "\n", "sys/fs/cgroup/a/cgroup.controllers": "\n",
			"sys/fs/cgroup/cpu,cpuacct/a/cpu.cfs_quota_us": "250000\n", "sys/fs/cgroup/cpu,cpuacct/a/cpu.cfs_period_us": "100000\n"}, 2.5, true},
		{"affinity below quota", map[string]string{
			"proc/self/status": "Cpus_allowed_list:\t3\n", "proc/self/cgroup": "0::/\n", "proc/self/mountinfo": v2Mount,
			"sys/fs/cgroup/cpu.max": "400000 100000\n"}, 1, true},
		{"malformed child keeps the parent's bound", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "0::/pod/app\n", "proc/self/mountinfo": v2Mount, "sys/fs/cgroup/cgroup.controllers": "cpu\n",
			"sys/fs/cgroup/pod/cpu.max": "200000 100000\n", "sys/fs/cgroup/pod/app/cpu.max": "garbage\n"}, 2, false},
		{"missing quota with the controller enabled", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "0::/app\n", "proc/self/mountinfo": v2Mount,
			"sys/fs/cgroup/cgroup.controllers": "cpu\n", "sys/fs/cgroup/app/cgroup.controllers": "cpu\n"}, 16, false},
		{"v1 quota file missing", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "4:cpu,cpuacct:/a\n", "proc/self/mountinfo": v1Mount,
			"sys/fs/cgroup/cpu,cpuacct/a/tasks": "1\n"}, 16, false},
		{"group outside the mount", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "0::/other/app\n",
			"proc/self/mountinfo": "30 24 0:26 /system.slice /sys/fs/cgroup rw - cgroup2 cgroup rw\n"}, 16, false},
		{"group outside the namespace", map[string]string{
			"proc/self/status": sixteen, "proc/self/cgroup": "0::/../app\n", "proc/self/mountinfo": v2Mount,
			"sys/fs/cgroup/cpu.max": "max 100000\n"}, 16, false},
		{"nothing readable uses the start count", nil, 12, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := CPULimit{Cores: tc.want, Complete: tc.complete}
			if got := readCPUAllowance(cpuFixture(t, tc.files), "linux", 12); got != want {
				t.Fatalf("allowance = %+v; want %+v", got, want)
			}
		})
	}
	if got := readCPUAllowance("", "darwin", 12); got != (CPULimit{Cores: 12, Complete: true}) {
		t.Fatalf("other systems = %+v; want the CPU count", got)
	}
}

func TestCPUAllowanceRefresh(t *testing.T) {
	now := time.Unix(0, 0)
	next, reads := CPULimit{Cores: 8, Complete: true}, 0
	c := cpuAllowanceCache{now: func() time.Time { return now }, read: func() CPULimit { reads++; return next }}
	check := func(cores float64, complete bool, wantReads int) {
		t.Helper()
		if got := c.get(); got != (CPULimit{Cores: cores, Complete: complete}) || reads != wantReads {
			t.Fatalf("allowance = %+v after %d reads; want %v, %v after %d", got, reads, cores, complete, wantReads)
		}
	}
	refresh := func(cores float64, complete bool) {
		next, now = CPULimit{Cores: cores, Complete: complete}, now.Add(cpuAllowanceTTL)
	}
	check(8, true, 1)
	next.Cores = 2
	check(8, true, 1) // still fresh
	refresh(4, true)
	check(4, true, 2) // a lowered quota applies
	refresh(16, false)
	check(4, false, 3) // an incomplete reading never relaxes the limit
	refresh(2, false)
	check(2, false, 4) // but it can tighten it
	refresh(16, true)
	check(16, true, 5) // a complete reading restores it
}
