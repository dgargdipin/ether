package personalize

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// Cross-surface dedupe. A Movies or TV Shows page (with DedupeHome on, the
// default) never repeats what the viewer's Home leads with in the same
// context: the titles in the first rows a person actually sees there, and
// the Home's own seeded rows (the same Because-you-watched seed, the same
// person). It is computed from the memoised Home assembly and the same
// layout pass the front end runs, so it is deterministic and cheap.

// Home lead window: the first leadRows rows of the Home as arranged for
// its layout, and the first leadItems titles of each.
const (
	leadRows  = 6
	leadItems = 10
)

// homeLead is what the Home leads with.
type homeLead struct {
	keys map[core.RatingKey]bool // taste keys (episodes fold onto shows)
	rows map[string]bool         // lead row ids without the screen prefix
	// same holds, for every row visible anywhere on the Home, the titles
	// it shows there: a section's copy of the same row (New & Noteworthy,
	// Trending) never opens with them either.
	same map[string]map[core.RatingKey]bool
	sig  uint64
}

// holds reports whether a title is held back from a section row.
func (l *homeLead) holds(rowID string, k core.RatingKey) bool {
	return l.keys[k] || l.same[rowID][k]
}

type homeLeadReadKey struct{}

// homeLeadFor computes the Home lead for a section request: the Home
// assembly for the same viewer and context (memoised, or the draft layout
// in a preview), arranged in Home order.
func (e *Engine) homeLeadFor(ctx context.Context, user *core.User, hc core.HubContext, limit int, wait bool, allow func(context.Context, *core.User, *core.Title) bool) *homeLead {
	ctx = context.WithValue(core.WithCatalogViewer(ctx, user), homeLeadReadKey{}, true)
	hhc := hc
	hhc.SectionID = 0
	p := e.homeWithPolicy(ctx, user, hhc, "", limit, wait, allow)
	rows := arrangePage(p.Rows, e.planFor(ctx, userID(user), surfHome), userID(user), hhc, legacyHomePicks)
	return leadFromRows(rows, min(limit, leadItems))
}

// leadFromRows collects the lead from arranged Home rows.
func leadFromRows(rows []core.HomeRow, items int) *homeLead {
	l := &homeLead{keys: map[core.RatingKey]bool{}, rows: map[string]bool{}, same: map[string]map[core.RatingKey]bool{}}
	seen := 0
	for _, r := range rows {
		if r.Hidden {
			continue
		}
		if discoveryPriority(r.Kind) >= 5 {
			seen++
		}
		if !behaviorForRowSource(r.Source).participatesInLead {
			continue // Continue Watching: in-progress titles never recur as picks
		}
		id := strings.TrimPrefix(r.HubID, "home.")
		same := map[core.RatingKey]bool{}
		for i, t := range r.Items {
			if i >= items {
				break
			}
			same[tasteKey(t.Key)] = true
			if seen <= leadRows {
				l.keys[tasteKey(t.Key)] = true
			}
		}
		l.same[id] = same
		if seen <= leadRows {
			l.rows[id] = true
		}
	}
	h := fnv.New64a()
	keys := make([]int64, 0, len(l.keys))
	for k := range l.keys {
		keys = append(keys, int64(k))
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, k := range keys {
		_, _ = h.Write([]byte(strconv.FormatInt(k, 36) + ","))
	}
	ids := make([]string, 0, len(l.same))
	for id := range l.same {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		lead := "-"
		if l.rows[id] {
			lead = "+"
		}
		_, _ = h.Write([]byte(lead + id + ":"))
		ks := make([]int64, 0, len(l.same[id]))
		for k := range l.same[id] {
			ks = append(ks, int64(k))
		}
		sort.Slice(ks, func(i, j int) bool { return ks[i] < ks[j] })
		for _, k := range ks {
			_, _ = h.Write([]byte(strconv.FormatInt(k, 36) + ","))
		}
		_, _ = h.Write([]byte(";"))
	}
	l.sig = h.Sum64() | 1 // never 0, which means "no dedupe"
	return l
}

// holdBackHomeLead splits a ranked row into the titles it may lead with
// and the Home lead's titles it holds back. A row the exclusion would
// leave too thin is demoted instead (surfaceMult): it keeps the held
// titles, after all of its own (demoted = true). A row left with almost
// nothing of its own would only repeat the Home and is dropped (unless the
// owner placed it or set it to Always).
func (a *assembly) holdBackHomeLead(c *candRow, items []candItem) (kept, held []candItem, demoted bool) {
	if a.lead == nil || len(a.lead.keys) == 0 && len(a.lead.same[c.id]) == 0 || !behaviorForRowSource(c.source).participatesInLead {
		return items, nil, false
	}
	// Resume rows, ranked charts and favorites keep their source order.
	if a.dedupeExempt(c) {
		return items, nil, false
	}
	if c.kind == KindNewReleases || c.kind == KindTrending {
		for _, it := range items {
			if a.lead.holds(c.id, tasteKey(it.t.Key)) {
				held = append(held, it)
			} else {
				kept = append(kept, it)
			}
		}
		if len(held) == 0 || len(kept) == 0 {
			return items, nil, false
		}
		return kept, held, true
	}
	if a.demoted == nil {
		a.demoted = map[*candRow]bool{}
	}
	if a.held == nil {
		a.held = map[*candRow][]core.RatingKey{}
	}
	kept = make([]candItem, 0, len(items))
	var visible []core.RatingKey
	cap := a.rowCap(c)
	for i, it := range items {
		if a.lead.holds(c.id, tasteKey(it.t.Key)) {
			held = append(held, it)
			if i < cap {
				visible = append(visible, it.t.Key)
			}
			continue
		}
		kept = append(kept, it)
	}
	if len(held) == 0 {
		return items, nil, false
	}
	thin, empty := max(c.minItems, 4), 2
	if c.minItems <= 1 || smallPersonalRow(c.kind) {
		thin, empty = 1, 1 // rows that are fine with one title (new seasons)
	}
	if len(kept) < thin {
		hubID := a.hubID(c)
		if len(kept) < empty && !smallPersonalRow(c.kind) && !a.ownerPlaced(c, hubID) && !a.ownerAlways(c, hubID) {
			// Nothing of its own to lead with: the page would only repeat
			// the Home's row.
			a.observeHomeOverlap(c, held)
			return nil, nil, false
		}
		a.demoted[c] = true
		return kept, held, true
	}
	a.observeHomeOverlap(c, held)
	a.held[c] = visible
	return kept, nil, false
}

// countHeld counts the distinct Home-lead titles kept off rows that made
// it onto the page (core.HomePreview.HomeDeduped).
func (a *assembly) countHeld(out []core.HomeRow) {
	on := map[string]bool{}
	for _, r := range out {
		on[r.HubID] = true
	}
	keys := map[core.RatingKey]bool{}
	for c, ks := range a.held {
		if !on[a.hubID(c)] {
			continue
		}
		for _, k := range ks {
			keys[k] = true
		}
	}
	a.homeDeduped = len(keys)
}

type appPageKeysOnlyKey struct{}

// AppPageKeysOnly reports when the caller uses the rendered row identities
// solely to deduplicate titles from the library's Recently Added feed.
func AppPageKeysOnly(ctx context.Context) bool {
	keysOnly, _ := ctx.Value(appPageKeysOnlyKey{}).(bool)
	return keysOnly
}

// PlexMoviesHomeKeysOnly identifies the title lookup for a Movies section's
// Recently Added overlap. Live guide rows cannot supply movie rating keys.
func PlexMoviesHomeKeysOnly(ctx context.Context) bool {
	return AppPageKeysOnly(ctx) && plexMoviesSectionScope(ctx)
}

func plexMoviesSectionScope(ctx context.Context) bool {
	scope := frontend.SectionHubScopeFrom(ctx)
	return scope.Library == core.LibraryMovies && scope.Media == core.TypeMovie
}

// RecentlyAddedHomeSkip returns the Home titles a library page's Recently
// Added leaves out. A front end that builds its own bounded feed removes
// them before taking its limit, as the engine's feed does, so the shelf
// shows the next additions instead of losing the ones Home already shows.
func (e *Engine) RecentlyAddedHomeSkip(ctx context.Context, user *core.User, hc core.HubContext, section string) map[core.RatingKey]bool {
	if user == nil {
		return nil
	}
	ctx = core.WithCatalogViewer(ctx, user)
	if hc.Now.IsZero() {
		hc.Now = e.now()
	}
	hc.Now = hc.Now.In(e.loc)
	if section != "" && section != surfHome && !core.PageKey(section).Valid() && !strings.HasPrefix(section, "library:") {
		section = e.pageSection(section, hc.SectionID)
	}
	return e.recentlyAddedHomeKeys(ctx, user, hc, e.planFor(ctx, user.ID, section))
}

// recentlyAddedHomeKeys finds the Home titles to skip before picking
// the library's recency window. A request reads them once: the feed's
// producer and the page layout both ask.
func (e *Engine) recentlyAddedHomeKeys(ctx context.Context, user *core.User, hc core.HubContext, pl *pagePlan) map[core.RatingKey]bool {
	if pl.key == core.PageHome || !pl.skipHome() || e.opts.AppPageRows == nil {
		return nil
	}
	hc.SectionID = 0
	key := fmt.Sprintf("personalize:recently-added-home-keys:%p:%d:%d:%s:%t", e, user.ID, hc.Now.Unix(), hc.Daypart, hc.Weekend)
	keys, _ := reqmemo.Do(ctx, key, func() (map[core.RatingKey]bool, error) {
		return e.readRecentlyAddedHomeKeys(ctx, user, hc), nil
	})
	return keys
}

func (e *Engine) readRecentlyAddedHomeKeys(ctx context.Context, user *core.User, hc core.HubContext) map[core.RatingKey]bool {
	ctx = context.WithValue(core.WithRowPreviewObserver(ctx, nil), appPageKeysOnlyKey{}, true)
	home, ok, err := e.opts.AppPageRows(ctx, user, core.PageHome, hc, libraryCardWindow)
	if !ok || err != nil {
		return nil
	}
	keys := make(map[core.RatingKey]bool)
	for i, row := range home {
		kind, _ := sourceOf(row.HubID, row.Kind)
		utility := kind == KindContinue || kind == KindRecentlyAdded
		if row.Hidden || (i >= leadRows && !utility) {
			continue
		}
		items := row.Items
		if !utility {
			items = items[:min(leadItems, len(items))]
		}
		for _, title := range items {
			keys[title.Key] = true
		}
	}
	return keys
}

// Frontends that supply an already bounded feed still use the same overlap
// rule. Their producer may have removed the overlaps before taking its limit.
func (e *Engine) skipHomeUtilityTitles(ctx context.Context, user *core.User, hc core.HubContext, pl *pagePlan, rows []core.HomeRow) []core.HomeRow {
	if !slices.ContainsFunc(rows, func(r core.HomeRow) bool {
		return r.Kind == KindRecentlyAdded && len(r.Items) > 0
	}) {
		return rows
	}
	keys := e.recentlyAddedHomeKeys(ctx, user, hc, pl)
	if len(keys) == 0 {
		return rows
	}
	observe := core.ObserveSkippedRowTitles(ctx)
	for i, row := range rows {
		if row.Kind != KindRecentlyAdded || len(row.Items) == 0 {
			continue
		}
		kept := slices.DeleteFunc(slices.Clone(row.Items), func(t core.Title) bool {
			if keys[t.Key] && observe != nil {
				observe(row.HubID, t, "home_overlap", "")
			}
			return keys[t.Key]
		})
		if len(kept) == len(row.Items) {
			continue
		}
		removed := len(row.Items) - len(kept)
		row.Items, row.Hub.Items = kept, kept
		row.Hub.ItemCount = max(0, row.Hub.ItemCount-removed)
		if len(kept) == 0 {
			row.EmptyReason, row.EmptyCount = "home-overlap", removed
			row.HiddenCode = row.EmptyReason
			row.HiddenReason = fmt.Sprintf("All %d titles already show on Home.", removed)
		} else if len(kept) < min(recentlyAddedMinItems, len(kept)+removed) {
			row.EmptyReason, row.EmptyCount, row.MinimumCount = "minimum-size", len(kept), recentlyAddedMinItems
			row.HiddenCode, row.HiddenReason = row.EmptyReason, "No titles right now"
		}
		rows[i] = row
	}
	return rows
}
