package collections

import (
	"context"
	"hash/fnv"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/schedule"
)

func rotatingCollection(spec core.CollectionSpec) bool {
	return spec.Rotate != nil && spec.Rotate.Size > 0
}

// rotate picks the subset of keys shown in the current period. Over one
// cycle (ceil(n/size) periods) every member is shown exactly once; each
// cycle uses a fresh deterministic shuffle, and within a window titles keep
// the collection's order. The result depends only on (id, keys, period),
// so every request in a period sees the same subset.
func rotate(keys []core.RatingKey, size int, every, id string, now time.Time) []core.RatingKey {
	n := len(keys)
	if size <= 0 || n <= size {
		return keys
	}
	period := periodIndex(every, now)
	windows := (n + size - 1) / size
	cycle := period / int64(windows)
	slot := int(period % int64(windows))

	h := fnv.New64a()
	h.Write([]byte(id))
	seed := h.Sum64() ^ uint64(cycle)*0x9e3779b97f4a7c15
	perm := rand.New(rand.NewPCG(seed, uint64(cycle))).Perm(n)

	start := slot * size
	end := start + size
	if end > n {
		// The last window of a cycle is topped up from the start so every
		// period shows a full set.
		end = n
	}
	picked := append([]int(nil), perm[start:end]...)
	for i := 0; len(picked) < size && i < start; i++ {
		picked = append(picked, perm[i])
	}
	sort.Ints(picked) // keep the collection's own order
	out := make([]core.RatingKey, len(picked))
	for i, p := range picked {
		out[i] = keys[p]
	}
	return out
}

// periodIndex counts days or weeks since the Unix epoch in local time.
func periodIndex(every string, now time.Time) int64 {
	_, off := now.Zone()
	days := (now.Unix() + int64(off)) / 86400
	if every == "weekly" {
		// Weeks start on Monday (1970-01-01 was a Thursday).
		return (days + 3) / 7
	}
	return days
}

// ---------------------------------------------------------------------------
// Scheduler

// Run refreshes scheduled collections until ctx ends: anything never built
// or edited since its last build right away, then hourly/daily/weekly per
// spec. Live collections are evaluated on request instead.
func (s *Service) Run(ctx context.Context) {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		s.RunDue(ctx)
		timer.Reset(s.tick)
	}
}

// defaultMaxPluginBuildsPerTick caps how many remote plugin-backed collections
// from any single add-on RunDue refreshes in one scheduler tick, so importing
// hundreds of add-on catalogues spreads refreshes naturally without bursting.
const defaultMaxPluginBuildsPerTick = 12

// pluginAddonID returns the owning plugin ID when a collection reads from a
// plugin list source ("plugin:<addonID>/<key>").
func pluginAddonID(sp core.CollectionSpec) string {
	for _, src := range sp.Sources {
		if rest, ok := strings.CutPrefix(src.Kind, "plugin:"); ok {
			if id, _, ok := strings.Cut(rest, "/"); ok && id != "" {
				return id
			}
		}
	}
	return ""
}

// RunDue rebuilds every collection that is due and returns how many were
// built.
func (s *Service) RunDue(ctx context.Context) int {
	return s.runDue(ctx, true, 0)
}

// RunDueRebuilds processes due builds outside the maintenance window. Keep
// builds serial and pause between attempts to spread out overdue work.
func (s *Service) RunDueRebuilds(ctx context.Context) int {
	return s.runDue(ctx, false, 250*time.Millisecond)
}

func (s *Service) runDue(ctx context.Context, maintenance bool, spacing time.Duration) int {
	if maintenance {
		s.repairMemberTiers(ctx)
	}
	rows, err := s.loadRows(ctx)
	if err != nil {
		s.log.Warn("collections: scheduler", "err", err)
		return 0
	}
	queued, err := s.queuedRebuilds(ctx)
	if err != nil {
		s.log.Warn("collections: read rebuild queue", "err", err)
	}
	indexInvalidated := false
	perAddonLimit := s.maxPluginBuildsPerTick
	if perAddonLimit <= 0 {
		perAddonLimit = defaultMaxPluginBuildsPerTick
	}
	addonBuilds := map[string]int{}
	built := 0
	attempted := false
	for _, row := range rows {
		if ctx.Err() != nil {
			break
		}
		if !row.builtin && row.owner > 0 && len(row.spec.Sources) == 1 && row.spec.Sources[0].Kind == "titles" && len(row.spec.Sources[0].Keys) == 0 {
			if maintenance {
				_ = s.deleteRow(ctx, row.id)
			}
			continue
		}
		forced := queued[row.id]
		if !forced && (row.seasonal() || !s.due(row)) {
			continue
		}
		addonID := pluginAddonID(row.spec)
		if addonID != "" && addonBuilds[addonID] >= perAddonLimit {
			continue
		}
		if attempted && spacing > 0 && !schedule.Wait(ctx, time.Now, spacing) {
			break
		}
		attempted = true
		if forced && !indexInvalidated {
			s.invalidateBuildIndex()
			indexInvalidated = true
		}
		bctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		if forced {
			bctx = context.WithValue(bctx, freshListContextKey{}, true)
		}
		_, err := s.build(bctx, row)
		cancel()
		if addonID != "" {
			addonBuilds[addonID]++
		}
		if err != nil {
			if ctx.Err() == nil {
				s.log.Warn("collections: refresh failed", "collection", row.spec.Name, "err", err)
			}
			continue
		}
		if forced {
			if _, err := s.db.ExecContext(ctx, `UPDATE collections_specs SET rebuild_queued=0 WHERE id=?`, row.id); err != nil {
				s.log.Warn("collections: clear queued rebuild", "id", row.publicID(), "err", err)
			}
		}
		built++
	}
	return built
}

func (s *Service) due(row *specRow) bool {
	if _, dynamic := etherSource(row.spec); dynamic {
		return false
	}
	if _, ok := localFacetSpec(row.spec); ok {
		return false
	}
	if row.spec.AddonSync != nil && row.spec.AddonSync.Removed {
		return false
	}
	if row.lastBuilt.IsZero() || row.buildHash == "" {
		return true // includes live collections, so the Studio has a count
	}
	interval := refreshInterval(row.spec.Refresh)
	minimum := s.minimumSourceRefresh(row.spec)
	if row.spec.Refresh == RefreshLive && minimum == 0 {
		return false
	}
	if minimum > interval {
		interval = minimum
	}
	return schedule.Due(s.now(), row.lastBuilt, interval)
}
