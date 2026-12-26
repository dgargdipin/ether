package personalize

import (
	"hash/fnv"
	"sort"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Keep a browsing page's positions through model, feedback and watch-state
// refreshes. This stores identities only: every retained item must still pass
// the current candidate generation, policy, context and cross-surface filters.
// A new context/layout or five minutes without browsing starts a fresh draft.
const presentationTTL = 5 * time.Minute
const maxPresentations = 256

type presentedRow struct {
	id   string
	keys []core.RatingKey
}
type presentation struct {
	bucket time.Time
	rows   []presentedRow
	at     time.Time
}

// rowDefinitions hashes the candidate roster, including owner-derived rows.
// A new roster must draft before cards can be reserved in their old shelves.
func rowDefinitions(section core.MediaType, groups ...[]*candRow) uint64 {
	h := fnv.New64a()
	for _, rows := range groups {
		for _, row := range rows {
			items := row.items
			if typed, ok := row.typed[section]; ok {
				items = typed
			}
			// A previously thin candidate can become eligible under the
			// same ID. Track its growth up to the normal draft window.
			size := strconv.Itoa(min(libraryCardWindow, len(items)))
			_, _ = h.Write([]byte(row.kind + "\x00" + row.id + "\x00" + size + "\x00"))
		}
		_, _ = h.Write([]byte{0})
	}
	return h.Sum64()
}

func pluginCandidateMembership(rows []*candRow) uint64 {
	h := fnv.New64a()
	for _, row := range rows {
		if row.kind != SourceShelf && row.kind != KindPluginFacet {
			continue
		}
		_, _ = h.Write([]byte(row.id + "\x00"))
		for _, item := range row.items {
			_, _ = h.Write([]byte(item.t.Key.String() + "\x00"))
		}
	}
	return h.Sum64()
}

func presentationKey(k memoKey, generic bool) memoKey {
	k.model, k.stats, k.intent, k.lead, k.libraryCandidates = 0, 0, 0, 0, 0
	k.cw = ""
	k.owner = 0 // owner collections are rebuilt live; their refresh is not a new browsing session
	k.pluginCandidates = 0
	// Android and Android TV poll /hubs with a new count and often a new
	// session id (memoKey carries neither client nor session). Those are the
	// same browsing visit: one bandit sample per viewer and library surface
	// until the window expires.
	k.limit = 0
	k.hour = 0
	// The first personal model should replace cold-start picks.
	if generic {
		k.model = 1
	}
	return k
}

func (e *Engine) assemblePage(a *assembly, key memoKey, draft bool) []core.HomeRow {
	// The ranker's sampling seed is shared by previews and clients. The
	// presentation cache only retains already delivered cards within a bucket.
	bucket := a.hc.Now.Truncate(time.Hour)
	a.visit = seeded("page", key.user, key.page, bucket.Unix()).Int64()
	if draft {
		return a.run()
	}
	e.presentationMu.Lock()
	now := e.now()
	if e.presentations == nil {
		e.presentations = map[memoKey]presentation{}
	}
	origKey := key
	key = presentationKey(origKey, a.model.generic)

	if old, ok := e.presentations[key]; ok && old.bucket.Equal(bucket) && !now.Before(old.at) && now.Sub(old.at) < presentationTTL {
		a.previous = old.rows
	} else if !a.model.generic && a.newViewer() {
		if coldOld, ok := e.presentations[presentationKey(origKey, true)]; ok && coldOld.bucket.Equal(bucket) && !now.Before(coldOld.at) && now.Sub(coldOld.at) < presentationTTL {
			a.previous = coldOld.rows
		}
	}
	e.presentationMu.Unlock()

	// Ranking can consult catalogue sources. Keep it outside the lock so
	// other viewers and libraries can read and publish their presentations.
	rows := a.run()
	if key.page == core.PageHome && a.plan != nil && a.plan.page.ListOrder {
		// The draft can recover a row into the reserve pool. Keep the
		// relative order of previously presented rows across both pools.
		retainHomeRowOrder(rows, a.previous)
	}
	if a.observe != nil {
		return rows
	}
	p := presentation{at: now, bucket: bucket}
	for _, row := range rows {
		if row.Hidden {
			continue
		}
		r := presentedRow{id: row.HubID}
		items := row.Items
		if a.outputLimit > 0 {
			items = items[:min(len(items), a.limit)]
		}
		for _, t := range items {
			r.keys = append(r.keys, t.Key)
		}
		p.rows = append(p.rows, r)
	}
	e.presentationMu.Lock()
	defer e.presentationMu.Unlock()
	if current, ok := e.presentations[key]; ok && current.at.After(now) {
		return rows
	}
	if len(e.presentations) >= maxPresentations {
		var oldest memoKey
		var at time.Time
		for k, v := range e.presentations {
			if at.IsZero() || v.at.Before(at) {
				oldest, at = k, v.at
			}
		}
		delete(e.presentations, oldest)
	}
	e.presentations[key] = p
	return rows
}

func retainHomeRowOrder(rows []core.HomeRow, previous []presentedRow) {
	if len(previous) == 0 {
		return
	}
	order := make(map[string]int, len(previous))
	for i, row := range previous {
		order[row.id] = i
	}
	var slots []int
	var retained []core.HomeRow
	for i, row := range rows {
		if _, ok := order[row.HubID]; ok && !row.Hidden {
			slots = append(slots, i)
			retained = append(retained, row)
		}
	}
	sort.SliceStable(retained, func(i, j int) bool {
		return order[retained[i].HubID] < order[retained[j].HubID]
	})
	for i, slot := range slots {
		rows[slot] = retained[i]
	}
}

func (e *Engine) clearPresentation(userID int64) {
	e.presentationMu.Lock()
	for k := range e.presentations {
		if k.user == userID {
			delete(e.presentations, k)
		}
	}
	e.presentationMu.Unlock()
	e.memoMu.Lock()
	for k := range e.memo {
		if k.user == userID {
			delete(e.memo, k)
		}
	}
	e.memoMu.Unlock()
}

func (a *assembly) retainRowOrder(rows []*rankedRow) {
	order := map[string]int{}
	for i, r := range a.previous {
		order[r.id] = i
	}
	sort.SliceStable(rows, func(i, j int) bool {
		pi, oi := order[rows[i].hubID]
		pj, oj := order[rows[j].hubID]
		if oi != oj {
			return oi
		}
		return oi && pi < pj
	})
}

func (a *assembly) previousCount(hubID string) int {
	for _, r := range a.previous {
		if r.id == hubID {
			return len(r.keys)
		}
	}
	return 0
}

// Reserve the surviving cards in their old row before any other row can
// draft them. Newly eligible cards fill holes at the tail. This prevents a
// changed Top 10 score from stealing cards out of every shelf below it.
func (a *assembly) retainItems(sel []*rankedRow, picked map[*rankedRow][]candItem, claimed map[core.RatingKey]bool, blocked func(*rankedRow, core.RatingKey) bool, inPhase func(*rankedRow) bool) {
	previous := map[string][]core.RatingKey{}
	for _, r := range a.previous {
		previous[r.id] = r.keys
	}
	for _, r := range sel {
		if r.c.source != core.RowSourceEngine || r.c.keepOrder || a.dedupeExempt(r.c) || r.d.repeats || !inPhase(r) {
			continue
		}
		eligible := map[core.RatingKey]candItem{}
		for _, it := range r.items {
			eligible[it.t.Key] = it
		}
		for _, k := range previous[r.hubID] {
			if len(picked[r]) >= a.rowCap(r.c) {
				break
			}
			if it, ok := eligible[k]; ok && !blocked(r, k) {
				picked[r] = append(picked[r], it)
				claimed[k] = true
			}
		}
	}
}

// A score change must not remove a still-eligible card merely because it
// fell outside MMR's bounded ranking window. Keep it available for reservation.
func (a *assembly) keepPreviouslyShown(c *candRow, eligible, ranked []candItem) []candItem {
	if c.source != core.RowSourceEngine {
		return ranked
	}
	wanted := map[core.RatingKey]bool{}
	for _, r := range a.previous {
		if r.id == a.hubID(c) {
			for _, k := range r.keys {
				wanted[k] = true
			}
			break
		}
	}
	for _, it := range ranked {
		delete(wanted, it.t.Key)
	}
	for _, it := range eligible {
		if wanted[it.t.Key] {
			ranked = append(ranked, it)
			delete(wanted, it.t.Key)
		}
	}
	return ranked
}

// Memo hits count as browsing activity, so a feedback refresh never starts a
// new visit merely because assembly was avoided by the response cache.
func (e *Engine) touchPresentation(k memoKey, generic bool) {
	e.presentationMu.Lock()
	defer e.presentationMu.Unlock()
	k = presentationKey(k, generic)
	if p, ok := e.presentations[k]; ok {
		p.at = e.now()
		e.presentations[k] = p
	}
}
