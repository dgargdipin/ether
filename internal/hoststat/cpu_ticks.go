package hoststat

import (
	"os"
	"strconv"
	"strings"
)

// LinuxCPUTotals adds the first eight /proc/stat CPU columns. Guest and
// guest_nice are already included in user and nice. The same calculation
// applies to raw ticks and to ticks converted to seconds.
func LinuxCPUTotals[T uint64 | float64](columns []T) (total, idle T) {
	for i, value := range columns[:min(len(columns), 8)] {
		total += value
		if i == 3 || i == 4 { // idle, iowait
			idle += value
		}
	}
	return total, idle
}

func readHostCPU(path string) (total, idle uint64, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	line, _, _ := strings.Cut(string(data), "\n")
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, false
	}
	var columns [8]uint64
	for i, f := range fields[1:min(len(fields), 1+len(columns))] {
		n, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		columns[i] = n
	}
	total, idle = LinuxCPUTotals(columns[:])
	return total, idle, true
}
