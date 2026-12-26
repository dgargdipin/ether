package catalog

import (
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// hydrationHold keeps metadata refreshes from starting before the server
// listens. A refresh fetches from the metadata provider and writes what it
// gets; started during startup by whatever reads a title first, sixteen of
// them at a time queued half-second catalogue writes ahead of startup's own
// and held the writer for 130 s on a 497,000-title library. Nothing waits for
// a refresh before the server listens, so none starts: the read is served
// from what is stored, exactly as when every refresh slot is busy, and the
// refresh happens when the title is next read with the server up.
//
// The hold also records who asked, by the first caller outside this package,
// so a start-up reader that still wants fresh metadata can be found from the
// log instead of from a writer stall.
type hydrationHold struct {
	held    atomic.Bool
	mu      sync.Mutex
	refused int
	kinds   map[string]int
	callers map[string]int
}

// HoldHydration refuses every metadata refresh until ReleaseHydration. A
// server calls it before it builds anything that reads the catalogue.
func (c *Catalog) HoldHydration() { c.hydrationHold.held.Store(true) }

// ReleaseHydration lets refreshes start again, once the server listens, and
// logs what was refused in the meantime.
func (c *Catalog) ReleaseHydration() {
	h := &c.hydrationHold
	if !h.held.Swap(false) {
		return
	}
	h.mu.Lock()
	refused, kinds, callers := h.refused, h.kinds, h.callers
	h.refused, h.kinds, h.callers = 0, nil, nil
	h.mu.Unlock()
	if refused == 0 {
		return
	}
	c.log.Info("catalogue: metadata refreshes asked for before the server was listening were not started; each runs when its title is next read",
		"refreshes", refused, "kinds", countsByName(kinds), "callers", countsByName(callers))
}

// hydrationRefused reports whether refreshes are held, and counts the ask.
func (c *Catalog) hydrationRefused(refreshKey string) bool {
	h := &c.hydrationHold
	if !h.held.Load() {
		return false
	}
	kind, _, _ := strings.Cut(refreshKey, ":")
	caller := "unknown"
	var pcs [24]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, "/ether/internal/") && !strings.Contains(frame.Function, "/ether/internal/catalog.") {
			caller = frame.Function[strings.LastIndex(frame.Function, "/")+1:]
			break
		}
		if !more {
			break
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refused++
	if h.kinds == nil {
		h.kinds, h.callers = map[string]int{}, map[string]int{}
	}
	h.kinds[kind]++
	// A bounded record: start-up has a handful of readers, not thousands.
	if _, seen := h.callers[caller]; seen || len(h.callers) < 32 {
		h.callers[caller]++
	}
	return true
}

func countsByName(counts map[string]int) []string {
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if counts[names[i]] != counts[names[j]] {
			return counts[names[i]] > counts[names[j]]
		}
		return names[i] < names[j]
	})
	for i, name := range names {
		names[i] = name + "=" + strconv.Itoa(counts[name])
	}
	return names
}
