package hoststat

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type cacheMemoryGroup struct {
	dir, limit, current string
}

func cacheGroupBudget(groups []cacheMemoryGroup, hard int64) (int64, int64, bool) {
	room := int64(math.MaxInt64)
	for _, group := range groups {
		b, err := os.ReadFile(filepath.Join(group.dir, group.limit))
		if err != nil {
			return 0, 0, false
		}
		raw := strings.TrimSpace(string(b))
		if raw == "max" {
			continue
		}
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return 0, 0, false
		}
		if n >= unlimitedSentinel {
			continue
		}
		if n == 0 {
			return 0, 0, false
		}
		b, err = os.ReadFile(filepath.Join(group.dir, group.current))
		used, parseErr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if err != nil || parseErr != nil || used < 0 {
			return 0, 0, false
		}
		limit := int64(n - n/10)
		if hard == 0 {
			hard = limit
		}
		hard = min(hard, limit)
		room = min(room, limit-used)
	}
	return hard, room, true
}
