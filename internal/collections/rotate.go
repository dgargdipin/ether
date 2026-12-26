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
// spec. Live collections are refreshed at their membership cache interval.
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

type pluginRefreshRetry struct {
	spec  string
	next  time.Time
	delay time.Duration
}

func (s *Service) pluginRefreshWaiting(row *specRow) bool {
	_, waiting := s.pluginRefreshRetry(row)
	return waiting
}

// pluginRefreshRetry is when a failed add-on refresh may run again, while it
// waits for that.
func (s *Service) pluginRefreshRetry(row *specRow) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	retry := s.pluginRetries[row.id]
	return retry.next, retry.spec == row.rawSpec && s.now().Before(retry.next)
}

func (s *Service) recordPluginRefresh(row *specRow, retryNeeded bool) (firstFailure bool) {
	maxDelay := max(s.tick, s.minimumSourceRefresh(row.spec))
	s.mu.Lock()
	defer s.mu.Unlock()
	if !retryNeeded {
		delete(s.pluginRetries, row.id)
		return false
	}
	if s.pluginRetries == nil {
		s.pluginRetries = make(map[int64]pluginRefreshRetry)
	}
	retry := s.pluginRetries[row.id]
	firstFailure = retry.spec != row.rawSpec || retry.delay == 0
	if firstFailure {
		retry = pluginRefreshRetry{spec: row.rawSpec, delay: s.tick}
	} else {
		retry.delay = min(retry.delay*2, maxDelay)
	}
	retry.next = s.now().Add(retry.delay)
	s.pluginRetries[row.id] = retry
	return firstFailure
}

// dueScan keeps each collection's next deadline in display order. Reaching
// one deadline only requires reading the rows that are due. Local changes
// and cluster hints reset it. The schedule revision also catches imports that
// write through a separate transaction.
type dueScan struct {
	deadlines   []collectionDeadline
	next        time.Time
	checked     time.Time
	revision    int64
	kinds       uint64
	maintenance bool
	deferred    bool // next is a bound from storage, without a list of deadlines
	// A pass that read its collections before an invalidation must not
	// replace the schedule after it.
	generation uint64
}

type collectionDeadline struct {
	id int64
	at time.Time
}

// scanBuildKey marks a build the refresh pass runs itself (see runDue).
type scanBuildKey struct{}

func (d *dueScan) resetLocked() {
	*d = dueScan{generation: d.generation + 1}
}

func (s *Service) recordScan(scan dueScan) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scan.generation == scan.generation {
		s.scan = scan
	}
}

func (s *Service) scheduledRows(ctx context.Context, now time.Time, scan dueScan, queued map[int64]bool, full bool) ([]collectionDeadline, map[int64]*specRow, error) {
	if !full {
		ids := make([]int64, 0, len(queued))
		queuedInScan := 0
		for _, deadline := range scan.deadlines {
			if queued[deadline.id] {
				queuedInScan++
			} else if now.Before(deadline.at) {
				continue
			}
			ids = append(ids, deadline.id)
		}
		if queuedInScan == len(queued) {
			byID, err := s.readRowsByIDs(ctx, ids, true)
			return scan.deadlines, byID, err
		}
		// A queued row can be absent from the schedule (for example a
		// seasonal collection). Read the full order for this explicit work.
	}
	rows, err := s.loadRows(ctx)
	if err != nil {
		return nil, nil, err
	}
	deadlines := make([]collectionDeadline, 0, len(rows))
	byID := make(map[int64]*specRow, len(rows))
	for _, row := range rows {
		deadlines = append(deadlines, collectionDeadline{id: row.id})
		byID[row.id] = row
	}
	return deadlines, byID, nil
}

func (s *Service) runDue(ctx context.Context, maintenance bool, spacing time.Duration) int {
	if maintenance {
		s.repairMemberTiers(ctx)
		s.recordMembersPlain(ctx)
	}
	queued, err := s.queuedRebuilds(ctx)
	if err != nil {
		s.log.Warn("collections: read rebuild queue", "err", err)
	}
	queueOK := err == nil
	s.mu.Lock()
	scan := s.scan
	s.mu.Unlock()
	now := s.now().Round(0)
	kinds := s.kindRegistry().revision()
	revision, revisionErr := s.scheduleRevision(ctx)
	full := !queueOK || revisionErr != nil || revision != scan.revision ||
		scan.checked.IsZero() || now.Before(scan.checked) || maintenance != scan.maintenance || kinds != scan.kinds ||
		(scan.deferred && (len(queued) != 0 || !now.Before(scan.next)))
	if !full && len(queued) == 0 && (scan.deferred || len(scan.deadlines) == 0 || now.Before(scan.next)) {
		return 0
	}
	next := dueScan{checked: now, revision: revision, kinds: kinds, maintenance: maintenance, generation: scan.generation}
	if full && queueOK && revisionErr == nil && len(queued) == 0 {
		if until := s.scheduleQuietUntil(ctx, now, maintenance); ctx.Err() == nil && now.Before(until) {
			next.next, next.deferred = until, true
			s.recordScan(next)
			return 0
		}
	}
	deadlines, rows, err := s.scheduledRows(ctx, now, scan, queued, full)
	if err != nil {
		s.log.Warn("collections: scheduler", "err", err)
		return 0
	}
	noteDue := func(id int64, at time.Time) {
		if len(next.deadlines) == 0 || at.Before(next.next) {
			next.next = at
		}
		next.deadlines = append(next.deadlines, collectionDeadline{id: id, at: at})
	}
	perAddonLimit := s.maxPluginBuildsPerTick
	if perAddonLimit <= 0 {
		perAddonLimit = defaultMaxPluginBuildsPerTick
	}
	addonBuilds := map[string]int{}
	built := 0
	attempted := false
	for _, deadline := range deadlines {
		if ctx.Err() != nil {
			break
		}
		row := rows[deadline.id]
		if row == nil {
			if !queued[deadline.id] && now.Before(deadline.at) {
				noteDue(deadline.id, deadline.at)
			}
			continue
		}
		if !row.builtin && row.owner > 0 && len(row.spec.Sources) == 1 && row.spec.Sources[0].Kind == "titles" && len(row.spec.Sources[0].Keys) == 0 {
			if maintenance {
				if err := s.deleteRow(ctx, row.id); err != nil {
					noteDue(row.id, time.Time{})
				}
			}
			continue
		}
		forced := queued[row.id]
		if !forced && (row.seasonal() || !s.due(row)) {
			if at, ok := s.dueAt(row); ok && !row.seasonal() {
				noteDue(row.id, at)
			}
			continue
		}
		addonID := pluginAddonID(row.spec)
		if addonID != "" && addonBuilds[addonID] >= perAddonLimit {
			noteDue(row.id, time.Time{})
			continue
		}
		if addonID != "" {
			if retry, waiting := s.pluginRefreshRetry(row); waiting {
				noteDue(row.id, retry)
				continue
			}
		}
		if attempted && spacing > 0 && !schedule.Wait(ctx, time.Now, spacing) {
			break
		}
		attempted = true
		// The pass's own build does not reset the scan it is recording.
		bctx, cancel := context.WithTimeout(context.WithValue(ctx, scanBuildKey{}, true), 5*time.Minute)
		if forced {
			bctx = context.WithValue(bctx, freshListContextKey{}, true)
		}
		ms, err := s.build(bctx, row)
		cancel()
		if addonID != "" {
			addonBuilds[addonID]++
		}
		if err != nil {
			noteDue(row.id, time.Time{})
			if addonID == "" && ctx.Err() == nil {
				s.log.Warn("collections: refresh failed", "collection", row.spec.Name, "err", err)
			}
			continue
		}
		if forced {
			if _, err := s.db.ExecContext(ctx, `UPDATE collections_specs SET rebuild_queued=0 WHERE id=?`, row.id); err != nil {
				s.log.Warn("collections: clear queued rebuild", "id", row.publicID(), "err", err)
			}
		}
		if ms == nil {
			noteDue(row.id, time.Time{})
		} else {
			rebuilt := *row
			rebuilt.lastBuilt, rebuilt.buildHash = ms.builtAt, ms.hash
			if ms.unchanged {
				rebuilt.lastBuilt = ms.loadedAt
			}
			rebuilt.partialBuild = ms.partialBuild
			if at, ok := s.dueAt(&rebuilt); ok && !row.seasonal() {
				noteDue(row.id, at)
			}
			if !ms.unchanged {
				built++
			}
		}
	}
	if queueOK && revisionErr == nil && ctx.Err() == nil {
		s.recordScan(next)
	}
	return built
}

func (s *Service) due(row *specRow) bool {
	last, interval, ok := s.refreshSchedule(row)
	return ok && schedule.Due(s.now(), last, interval)
}

func (s *Service) partialBuildDue(row *specRow) bool {
	return schedule.Due(s.now(), row.lastBuilt, s.tick)
}

// dueAt is when due(row) becomes true, for a row the schedule builds.
func (s *Service) dueAt(row *specRow) (time.Time, bool) {
	last, interval, ok := s.refreshSchedule(row)
	if !ok || last.IsZero() {
		return time.Time{}, ok
	}
	return last.Add(interval), true
}

// refreshSchedule is a row's last build and refresh interval; ok is false
// for a row the schedule never builds. A zero last means due now.
func (s *Service) refreshSchedule(row *specRow) (last time.Time, interval time.Duration, ok bool) {
	if _, dynamic := etherSource(row.spec); dynamic {
		return time.Time{}, 0, false
	}
	if _, ok := localFacetSpec(row.spec); ok {
		return time.Time{}, 0, false
	}
	if row.spec.AddonSync != nil && row.spec.AddonSync.Removed {
		return time.Time{}, 0, false
	}
	if row.lastBuilt.IsZero() || row.buildHash == "" {
		return time.Time{}, 0, true // includes live collections, so the Studio has a count
	}
	if row.partialBuild {
		return row.lastBuilt, s.tick, true
	}
	interval = refreshInterval(row.spec.Refresh)
	minimum := s.minimumSourceRefresh(row.spec)
	if row.spec.Refresh == RefreshLive && minimum == 0 {
		interval = s.liveTTL
	}
	if minimum > interval {
		interval = minimum
	}
	return row.lastBuilt, interval, true
}
