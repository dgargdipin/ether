package collections

import (
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

// maxMembers caps how many titles a collection keeps (before its limit).
const maxMembers = 5000

// buildResult is one evaluation of a spec.
type buildResult struct {
	keys       []core.RatingKey // sorted members, before the spec's limit
	total      int              // matches (may exceed len(keys) when capped)
	warnings   []string
	incomplete bool
	// A partial add-on list keeps the previous build on refresh.
	partialList string
	// A failed rule lookup leaves membership unknown, even on a first build.
	rulesIncomplete bool
	snap            *snapshot
	personal        []*rule // per-user rules, applied when serving
	personalX       []*rule // per-user exclusions, applied when serving
	// unshared (only for match "any" with per-user rules) lists members that
	// met none of the shared rules; they need a per-user rule to hold.
	unshared map[core.RatingKey]bool
	spec     core.CollectionSpec
	builtAt  time.Time
	hash     string
	resolved core.CollectionSpec // spec with labels resolved to ids
	// For a build deltas can keep (delta.go): the change journal position
	// it read the catalogue at, and each member's sort key.
	changeEpoch int64
	changePos   int64
	sortKeys    map[core.RatingKey]string
}

// itemCount is what the owner sees: matches capped by the limit.
func (b *buildResult) itemCount() int {
	n := b.total
	if b.spec.Limit > 0 && n > b.spec.Limit {
		n = b.spec.Limit
	}
	return n
}

type evalOptions struct {
	seed string // stable id for random sort
	// persist joins external titles to the catalogue (builds); previews
	// only overlay them.
	persist       bool
	prior         []core.RatingKey
	boundAirFetch bool
	// only, for a delta (delta.go), restricts the catalogue to these titles.
	only []core.RatingKey
	// now, when set, is the evaluation's time.
	now time.Time
}

// cand is a candidate title with the rules a source already guarantees.
type cand struct {
	e       *entry
	order   int
	airDate int64 // selected TV date, 0 when unknown
	assured map[*rule]bool
}

// evaluate runs a spec end to end: gather, join, filter, sort.
func (s *Service) evaluate(ctx context.Context, spIn core.CollectionSpec, opt evalOptions) (*buildResult, error) {
	sp := cloneSpec(spIn)
	s.normalizeScope(ctx, &sp)
	if err := s.validate(&sp); err != nil {
		return nil, err
	}
	rules, err := compileRules(sp.Rules)
	if err != nil {
		return nil, err
	}
	excludes, err := compileRules(sp.Exclude)
	if err != nil {
		return nil, err
	}
	res := &buildResult{spec: sp, builtAt: s.now()}
	if !opt.now.IsZero() {
		res.builtAt = opt.now
	}
	warn := func(format string, args ...any) { res.warnings = append(res.warnings, fmt.Sprintf(format, args...)) }
	lookupFailed := func(format string, args ...any) {
		res.incomplete = true
		res.rulesIncomplete = true
		warn(format, args...)
	}

	// Resolve names <-> ids in rules (keyword names for local matching,
	// ids for TMDB pushdown).
	if !sp.LocalOnly {
		s.resolveRuleRefs(ctx, rules, lookupFailed)
		s.resolveRuleRefs(ctx, excludes, lookupFailed)
	}
	// Per-user rules (watched, in progress) are applied when serving each
	// viewer; the build works on everything else.
	rules = splitPersonal(rules, &res.personal)
	excludes = splitPersonal(excludes, &res.personalX)

	core.ReportDescribeStage(ctx, "find")
	bounded := IsSearchPreview(ctx)
	// snap is the catalogue the evaluation reads. A bounded preview reads a
	// fixed window and a list of published picks reads its picks; any other
	// evaluation reads the titles its rules could match once its sources
	// are gathered (ruleSnapshot).
	var snap *snapshot
	if bounded {
		snap = &snapshot{entries: map[core.RatingKey]*entry{}, builtAt: res.builtAt}
	} else {
		snap, err = s.evaluationSnapshot(ctx, sp, res.builtAt)
		if err != nil {
			return nil, fmt.Errorf("collections: published picks: %w", err)
		}
	}

	// Gather every source concurrently.
	results := make([]sourceResult, len(sp.Sources))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, src := range sp.Sources {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, src core.CollectionSource) {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = s.gather(ctx, &sp, src, rules, res.builtAt)
		}(i, src)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res.resolved = cloneSpec(sp)
	anySourceOK := false
	for _, r := range results {
		if r.err == nil {
			anySourceOK = true
			break
		}
	}
	for i, r := range results {
		res.incomplete = res.incomplete || r.incomplete || r.err != nil
		if res.partialList == "" {
			res.partialList = r.partialList
		}
		if r.err != nil {
			if len(results) > 1 && anySourceOK {
				res.warnings = append(res.warnings, fmt.Sprintf("%s: %v", sourceName(sp.Sources[i]), r.err))
				continue
			}
			return nil, r.err
		}
		res.warnings = append(res.warnings, r.warnings...)
		if r.resolvedID > 0 && res.resolved.Sources[i].ID <= 0 {
			res.resolved.Sources[i].ID = r.resolvedID
		}
		if r.resolvedLabel != "" && res.resolved.Sources[i].Label == "" {
			res.resolved.Sources[i].Label = r.resolvedLabel
		}
	}
	hasCatalog := false
	for _, r := range results {
		if r.all {
			hasCatalog = true
		}
	}

	if bounded && hasCatalog {
		snap, err = s.searchCatalogueSnapshot(ctx, sp, rules, res.builtAt)
		if err != nil {
			return nil, fmt.Errorf("collections: catalogue candidates: %w", err)
		}
	}

	// Push rules the mirror only partly knows (keywords, people, runtime…)
	// down to TMDB discover so the whole catalogue is searched for them.
	assured := map[core.RatingKey]map[*rule]bool{}
	var pushed []core.Title
	if hasCatalog && s.api.configured() && !sp.LocalOnly {
		pushed, assured = s.pushdown(ctx, &sp, rules, res.builtAt, lookupFailed)
	} else if hasCatalog && !sp.LocalOnly {
		for _, r := range rules {
			if r.detailOnly() && r.field != "watchProvider" {
				warn("%s is only known for titles whose details were fetched; connect TMDB for complete results", r.field)
				break
			}
		}
	}

	// Title searches and watch providers are resolved before the catalogue
	// is read, so the read can be bounded by them.
	providerTitles := []core.Title{}
	var providerJoins [][]core.Title
	// Watch-provider rules need the provider's catalogue from TMDB.
	ec := &evalCtx{now: res.builtAt, providers: map[*rule]map[core.RatingKey]bool{}}
	includeProvider := map[*rule]bool{}
	for _, r := range rules {
		includeProvider[r] = true
	}
	for _, r := range append(append([]*rule{}, rules...), excludes...) {
		if err := s.loadTitleRule(ctx, ec, r); err != nil {
			return nil, err
		}
		if r.field == "watchProvider" {
			set, titles, complete := s.providerSet(ctx, &sp, r, includeProvider[r], rules, warn)
			if !complete {
				res.incomplete = true
				res.rulesIncomplete = true
			}
			ec.providers[r] = set
			providerTitles = append(providerTitles, titles...)
			providerJoins = append(providerJoins, titles)
		}
	}

	// Join external and plugin titles to the snapshot (and TMDB titles to the browsable catalogue).
	var external []core.Title
	for _, r := range results {
		external = append(external, r.titles...)
	}
	external = append(external, pushed...)
	if snap == nil {
		// Every title a source names, pushdown found or a provider lists
		// is read with the rule matches, so a title already in the
		// catalogue is never joined again.
		var named []core.RatingKey
		for _, r := range results {
			named = append(named, r.keys...)
		}
		for _, t := range append(slices.Clone(external), providerTitles...) {
			named = append(named, t.Key)
		}
		named = append(named, opt.prior...)
		anyPersonal := sp.Match == MatchAny && len(res.personal) > 0
		if opt.only != nil {
			snap, err = s.onlySnapshot(ctx, opt.only, res.builtAt)
		} else {
			if opt.persist && hasCatalog && s.deltaCapable(ctx, sp) {
				// Deltas keep this build from the catalogue's changes after
				// the position read before the catalogue is. Without one,
				// the next refresh reads in full.
				if res.changeEpoch, res.changePos, err = s.deltaPosition(ctx); err != nil {
					s.log.Debug("collections: the change journal is not available", "err", err)
					res.changeEpoch, res.changePos = 0, 0
				}
			}
			snap, err = s.ruleSnapshot(ctx, sp, rules, excludes, ec, hasCatalog, anyPersonal, named, res.builtAt)
		}
		if err != nil {
			return nil, fmt.Errorf("collections: catalogue read: %w", err)
		}
	}
	catalogueOrder := snap.order
	var keyOnly []core.RatingKey
	for _, r := range results {
		for _, k := range r.keys {
			if _, ok := snap.entries[k]; !ok {
				keyOnly = append(keyOnly, k)
			}
		}
	}
	if len(keyOnly) > 0 {
		external = append(external, s.titlesFor(ctx, keyOnly)...)
	}
	snap, err = s.join(ctx, snap, external, opt.persist, res.builtAt)
	if err != nil {
		return nil, err
	}
	for _, titles := range providerJoins {
		snap, err = s.join(ctx, snap, titles, opt.persist, res.builtAt)
		if err != nil {
			return nil, err
		}
	}

	core.ReportDescribeStage(ctx, "check")
	if sp.ReleaseMode == "upcoming" || sp.ReleaseMode == "mixed" {
		candidates := map[core.RatingKey]bool{}
		for _, e := range snap.order {
			if e.released > ec.now.Unix() {
				candidates[e.key] = true
			}
		}
		for _, t := range append(external, providerTitles...) {
			if !t.Released.IsZero() && t.Released.After(ec.now) {
				candidates[t.Key] = true
			}
		}
		for _, k := range opt.prior {
			candidates[k] = true
		}
		keys := make([]core.RatingKey, 0, len(candidates))
		for k := range candidates {
			if k.Kind() == core.KindMovie || k.Kind() == core.KindShow {
				keys = append(keys, k)
			}
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		refresher, ok := s.cat.(core.AuthoritativeTitleRefresher)
		entries := make([]*entry, 0, len(keys))
		in := newInterner()
		failures := 0
		refreshCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		for i, k := range keys {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var t *core.Title
			var err error
			if !ok || i >= 500 || refreshCtx.Err() != nil {
				err = errors.New("refresh unavailable or budget exhausted")
			} else {
				t, err = refresher.RefreshTitle(refreshCtx, k, opt.persist)
			}
			if err != nil || t == nil || t.Released.IsZero() {
				failures++
				if old := snap.entries[k]; old != nil {
					copy := *old
					copy.released = 0
					entries = append(entries, &copy)
				}
				continue
			}
			if old := snap.entries[k]; old != nil && t.CatalogAddedAt == 0 {
				t.CatalogAddedAt = old.catalogAdded
			}
			entries = append(entries, entryFromTitle(*t, in, ec.now))
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if failures > 0 {
			warn("Upcoming dates could not be refreshed for %d titles; they were excluded", failures)
		}
		snap = mergeEntries(snap, entries)
	}

	if !bounded {
		catalogueOrder = snap.order
	}

	// Union candidates in source order.
	cands := make([]*cand, 0, 256)
	seen := map[core.RatingKey]*cand{}
	addKey := func(k core.RatingKey) {
		if c := seen[k]; c != nil {
			return
		}
		e := snap.entries[k]
		if e == nil {
			return
		}
		c := &cand{e: e, order: len(cands)}
		seen[k] = c
		cands = append(cands, c)
	}
	for _, r := range results {
		switch {
		case r.all:
			for _, e := range catalogueOrder {
				addKey(e.key)
			}
			for _, t := range r.titles {
				addKey(t.Key)
			}
			// Pushdown matches come right after the catalogue they extend.
			for _, t := range pushed {
				addKey(t.Key)
			}
		default:
			for _, t := range r.titles {
				addKey(t.Key)
			}
			for _, k := range r.keys {
				addKey(k)
			}
		}
		for k, rs := range r.assured {
			m := assured[k]
			if m == nil {
				m = map[*rule]bool{}
				assured[k] = m
			}
			for _, x := range rs {
				m[x] = true
			}
		}
	}
	if sp.HasLibraryScope() || (sp.MediaType == MediaMixed && specHasNonCatalogScopes(sp) && !slices.Contains(sp.ContentScope, "all")) {
		keys := make([]core.RatingKey, len(cands))
		for i, c := range cands {
			keys[i] = c.e.key
		}
		members, err := s.scopedMembers(ctx, sp, keys)
		if err != nil {
			return nil, err
		}
		cands = slices.DeleteFunc(cands, func(c *cand) bool { return !members[c.e.key] })
	}
	for k, as := range assured {
		if c := seen[k]; c != nil {
			c.assured = as
		}
	}

	externalKeys := map[core.RatingKey]bool{}
	for _, t := range external {
		if t.Type == core.TypeShow && !t.Key.IsPluginKey() {
			externalKeys[t.Key] = true
		}
	}
	for _, t := range providerTitles {
		if t.Type == core.TypeShow && !t.Key.IsPluginKey() {
			externalKeys[t.Key] = true
		}
	}
	airCtx := ctx
	if (!opt.persist || opt.boundAirFetch) && needsAirDateHydration(sp) && s.api.configured() {
		fetchCtx, cancel := context.WithTimeout(ctx, requestAirTimeout)
		defer cancel()
		airCtx = context.WithValue(ctx, requestAirBudgetKey{}, &requestAirBudget{ctx: fetchCtx, remaining: airFetchBudget})
	}
	if err := s.evalAirRules(airCtx, &sp, cands, externalKeys, rules, excludes, ec); err != nil {
		return nil, fmt.Errorf("collections: air-date rules: %w", err)
	}

	// Release dates are mandatory for movies and shows, including explicit upcoming sources.
	// Plugin items (books, albums, photos) may carry no release date outside upcoming-only specs.
	nowUnix := ec.now.Unix()
	// With match "any", per-user rules are alternatives to the shared ones:
	// a title failing every shared rule may still match for some viewer, so
	// the build keeps it and serving decides.
	anyPersonal := sp.Match == MatchAny && len(res.personal) > 0

	var sections map[int]core.MediaType
	if s.librarySections != nil {
		sections = s.librarySections(ctx)
	}

	// Filter.
	want := func(e *entry) bool {
		return entryMatchesSpecType(sp, e, sections)
	}
	removed := excludedKeySet(sp.ExcludeKeys)
	var kept []*cand
	for _, c := range cands {
		if !want(c.e) || removed[c.e.key] {
			continue
		}
		if c.e.released == 0 {
			if (!sp.WatchOrder && !c.e.key.IsPluginKey()) || sp.ReleaseMode == "upcoming" {
				continue
			}
		} else if (sp.ReleaseMode == "upcoming" && c.e.released <= nowUnix) ||
			(c.e.released > nowUnix && (sp.ReleaseMode != "upcoming" && sp.ReleaseMode != "mixed" || c.e.released > ec.now.AddDate(0, 0, sp.LookaheadDays).Unix())) {
			continue
		}
		shared := true
		if anyPersonal {
			shared = len(rules) > 0 && matchesRules(c, rules, sp.Match, ec)
		} else if !matchesRules(c, rules, sp.Match, ec) {
			continue
		}
		excluded := false
		for _, x := range excludes {
			if x.match(c.e, ec) {
				excluded = true
				break
			}
		}
		if !excluded {
			kept = append(kept, c)
			if !shared {
				if res.unshared == nil {
					res.unshared = map[core.RatingKey]bool{}
				}
				res.unshared[c.e.key] = true
			}
		}
	}

	if sp.Sort == "latestEpisode" || sp.Sort == "latestSeasonPremiere" {
		unknown, stale, err := s.hydrateAirDates(airCtx, kept, sp.Sort, ec.now, !sp.LocalOnly)
		if err != nil {
			return nil, fmt.Errorf("collections: air dates: %w", err)
		}
		if stale > 0 {
			warn("Air dates may be out of date for %d shows; they will refresh as the collection updates", stale)
		}
		if unknown > 0 {
			warn("Air dates are still loading or unavailable for %d shows; shows without dates appear last", unknown)
		}
	}
	sortCands(kept, sp.Sort, sp.SortDesc, randomSeed(opt.seed, sp, ec.now))
	res.total = len(kept)
	if res.changePos > 0 && len(kept) >= maxMembers {
		// A capped build leaves matches out, which a delta cannot see.
		res.changeEpoch, res.changePos = 0, 0
	}
	if res.changePos > 0 || opt.only != nil {
		res.sortKeys = make(map[core.RatingKey]string, len(kept))
		for _, c := range kept {
			res.sortKeys[c.e.key] = memberSortKey(sp.Sort, sp.SortDesc, c.e)
		}
	}
	if anyPersonal {
		// Unshared members are only candidates for per-viewer rules: the
		// count and the cap belong to titles meeting a shared rule, which
		// keep their places ahead of the candidates (each group in sort
		// order) so a large catalogue cannot crowd real matches out.
		res.total = len(kept) - len(res.unshared)
		kept = sharedFirst(kept, res.unshared, maxMembers)
	}
	if len(kept) > maxMembers {
		kept = kept[:maxMembers]
		if sp.Limit == 0 && res.total > maxMembers {
			warn("%d titles match; only the first %d are kept", res.total, maxMembers)
		}
	}
	res.keys = make([]core.RatingKey, len(kept))
	for i, c := range kept {
		res.keys[i] = c.e.key
	}
	res.snap = snap
	if len(kept) == 0 && len(res.warnings) == 0 {
		if len(cands) == 0 && IsPreview(ctx) {
			warn("%s", extend.T("No titles are available from these sources yet.").Source)
		} else if len(cands) > 0 && !IsPreview(ctx) {
			warn("no titles match; loosen the rules or add a source")
		}
	}
	res.hash = buildHash(sp, res.keys, res.unshared)
	return res, nil
}

// A source-ordered list of already-published picks has no catalogue-wide
// rules or ranking. Load just its explicit keys, including the card facets.
// If a pick is still missing or unpublished, the normal evaluator resolves
// it and handles promotion into the catalogue for persisted builds.
//
// It returns nil when the spec is not such a list or a pick cannot be read
// that way; the evaluation then reads the catalogue with ruleSnapshot.
func (s *Service) evaluationSnapshot(ctx context.Context, sp core.CollectionSpec, now time.Time) (*snapshot, error) {
	if sp.Sort != "source" || len(sp.Rules) != 0 || len(sp.Exclude) != 0 || hasPluginHandPick(sp) ||
		slices.ContainsFunc(sp.Sources, func(src core.CollectionSource) bool { return src.Kind != "titles" }) {
		return nil, nil
	}
	var keys []core.RatingKey
	seen := map[core.RatingKey]bool{}
	for _, source := range sp.Sources {
		for _, raw := range source.Keys {
			key, _ := core.ParseRatingKey(raw) // the spec was validated above
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	titles, err := s.mirror.PublishedTitleCards(ctx, keys)
	if err != nil || len(titles) != len(keys) {
		return nil, nil
	}
	snap := &snapshot{entries: make(map[core.RatingKey]*entry, len(titles)), builtAt: now}
	in := newInterner()
	for _, title := range titles {
		snap.entries[title.Key] = entryFromTitle(title, in, now)
	}
	return snap, nil
}

// sharedFirst bounds an any-match build with per-viewer rules to limit
// members: titles meeting a shared rule first, then the per-viewer
// candidates, each group in its sorted order. Candidates cut off are
// forgotten from unshared.
func sharedFirst(kept []*cand, unshared map[core.RatingKey]bool, limit int) []*cand {
	if len(kept) <= limit {
		return kept
	}
	ordered := make([]*cand, 0, len(kept))
	for _, c := range kept {
		if !unshared[c.e.key] {
			ordered = append(ordered, c)
		}
	}
	for _, c := range kept {
		if unshared[c.e.key] {
			ordered = append(ordered, c)
		}
	}
	for _, c := range ordered[limit:] {
		delete(unshared, c.e.key)
	}
	return ordered
}

func splitPersonal(rs []*rule, personal *[]*rule) []*rule {
	out := rs[:0:0]
	for _, r := range rs {
		if r.personal() {
			*personal = append(*personal, r)
			continue
		}
		out = append(out, r)
	}
	return out
}

// Only collection evaluation loads these sets. Client reads use the stored
// membership, including the shared match state of collections with viewer rules.
func (s *Service) loadTitleRule(ctx context.Context, ec *evalCtx, r *rule) error {
	if r.class != classTitleText || ec.titleMatches[r.text] != nil {
		return nil
	}
	keys, err := catalog.NewMirror(s.db, nil).TitleSearchKeys(ctx, r.text)
	if err != nil {
		return fmt.Errorf("collections: title search: %w", err)
	}
	if ec.titleMatches == nil {
		ec.titleMatches = make(map[string]map[core.RatingKey]bool)
	}
	ec.titleMatches[r.text] = keys
	return nil
}

func matchesRules(c *cand, rules []*rule, match string, ec *evalCtx) bool {
	if len(rules) == 0 {
		return true
	}
	if match == MatchAny {
		for _, r := range rules {
			if c.assured[r] || r.match(c.e, ec) {
				return true
			}
		}
		return false
	}
	for _, r := range rules {
		if !c.assured[r] && !r.match(c.e, ec) {
			return false
		}
	}
	return true
}

func randomSeed(seed string, sp core.CollectionSpec, now time.Time) uint64 {
	h := fnv.New64a()
	h.Write([]byte(seed))
	h.Write([]byte(sp.Name))
	h.Write([]byte(now.Format("2006-01-02")))
	return h.Sum64()
}

func (s *Service) loadAirDates(ctx context.Context, cs []*cand, mode string, now time.Time) error {
	dates, err := catalog.NewMirror(s.db, nil).AirDates(ctx, now, mode == "latestSeasonPremiere")
	if err != nil {
		return err
	}
	for _, c := range cs {
		if !c.e.key.IsPluginKey() && c.e.typ == core.TypeShow {
			c.airDate = dates[c.e.key]
		}
	}
	return nil
}

func sortCands(cs []*cand, mode string, desc bool, seed uint64) {
	if mode == "random" {
		sort.SliceStable(cs, func(i, j int) bool { return cs[i].e.key < cs[j].e.key })
		r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		r.Shuffle(len(cs), func(i, j int) { cs[i], cs[j] = cs[j], cs[i] })
		return
	}
	less := func(a, b *cand) (bool, bool) { // (less, equal)
		switch mode {
		case "rating":
			if a.e.rating != b.e.rating {
				return a.e.rating < b.e.rating, false
			}
			return a.e.votes < b.e.votes, a.e.votes == b.e.votes
		case "latestEpisode", "latestSeasonPremiere":
			return a.airDate < b.airDate, a.airDate == b.airDate
		case "released":
			return a.e.released < b.e.released, a.e.released == b.e.released
		case "title":
			return a.e.sortTitle < b.e.sortTitle, a.e.sortTitle == b.e.sortTitle
		case "added":
			return a.e.displayAdded < b.e.displayAdded, a.e.displayAdded == b.e.displayAdded
		case "source":
			return a.order < b.order, a.order == b.order
		default: // popularity, personal (re-ranked per user when served)
			return a.e.pop < b.e.pop, a.e.pop == b.e.pop
		}
	}
	switch mode {
	case "personal":
		desc = true
	case "source":
		// The list's own order has no direction. The editor hides the
		// switch, so a spec may carry the default "descending" (#264).
		desc = false
	}
	sort.SliceStable(cs, func(i, j int) bool {
		if mode == "latestEpisode" || mode == "latestSeasonPremiere" {
			if (cs[i].airDate == 0) != (cs[j].airDate == 0) {
				return cs[i].airDate != 0
			}
		}
		l, eq := less(cs[i], cs[j])
		if eq {
			// Ties: popularity, then key, for a stable result.
			if cs[i].e.pop != cs[j].e.pop {
				return cs[i].e.pop > cs[j].e.pop
			}
			return cs[i].e.key < cs[j].e.key
		}
		if desc {
			return !l
		}
		return l
	})
}

func buildHash(sp core.CollectionSpec, keys []core.RatingKey, unshared map[core.RatingKey]bool) string {
	h := sha1.New()
	js, _ := specJSON(sp)
	h.Write([]byte(js))
	for _, k := range keys {
		h.Write([]byte(strconv.FormatInt(int64(k), 10)))
		if unshared[k] {
			h.Write([]byte{'?'})
		}
		h.Write([]byte{','})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// join makes TMDB titles part of the browsable catalogue (as a search
// does) so Plex can browse and play every member, and adds them to the
// index. Plugin items are overlaid on the evaluation snapshot without writing
// to catalog_titles. Previews (persist=false) only overlay titles on the
// snapshot, so trying out a source never changes the library. It returns the
// snapshot to evaluate against.
func (s *Service) join(ctx context.Context, snap *snapshot, titles []core.Title, persist bool, now time.Time) (*snapshot, error) {
	mirror := catalog.NewMirror(s.db, func() time.Time { return now })
	var fresh []core.Title
	var pluginFresh []core.Title
	seen := map[core.RatingKey]bool{}
	for _, t := range titles {
		if t.Key == 0 || seen[t.Key] {
			continue
		}
		if t.Key.IsPluginKey() {
			seen[t.Key] = true
			if _, ok := snap.entries[t.Key]; !ok {
				pluginFresh = append(pluginFresh, t)
			}
			continue
		}
		if t.Type != core.TypeMovie && t.Type != core.TypeShow {
			continue
		}
		seen[t.Key] = true
		if _, ok := snap.entries[t.Key]; ok {
			continue
		}
		fresh = append(fresh, t)
	}
	overlayPlugins := func(base *snapshot) *snapshot {
		if len(pluginFresh) == 0 {
			return base
		}
		in := newInterner()
		entries := make([]*entry, 0, len(pluginFresh))
		for _, t := range pluginFresh {
			entries = append(entries, entryFromTitle(t, in, now))
		}
		return mergeEntries(base, entries)
	}
	if len(fresh) == 0 {
		return overlayPlugins(snap), nil
	}
	if !persist {
		if d := deferredWritesFrom(ctx); d != nil {
			// A read request stores nothing; the detached saver stores
			// these titles with the build.
			if err := s.canStoreJoined(fresh, now); err != nil {
				return nil, err
			}
			d.addTitles(fresh)
		}
		keys := make([]core.RatingKey, len(fresh))
		for i, t := range fresh {
			keys[i] = t.Key
		}
		known := map[core.RatingKey]core.Title{}
		if loaded, err := mirror.TitlesIncludingFuture(ctx, keys); err == nil {
			for _, t := range loaded {
				known[t.Key] = t
			}
		}
		in := newInterner()
		entries := make([]*entry, 0, len(fresh)+len(pluginFresh))
		for _, t := range fresh {
			if stored, ok := known[t.Key]; ok {
				t.CatalogAddedAt, t.AddedAt = stored.CatalogAddedAt, stored.AddedAt
				if len(stored.Genres) > 0 {
					t = stored
				}
			}
			// A preview projects when a newly published title would enter Ether.
			if t.CatalogAddedAt == 0 && t.IsReleased(now) {
				t.CatalogAddedAt = now.Unix()
			}
			entries = append(entries, entryFromTitle(t, in, now))
		}
		for _, t := range pluginFresh {
			entries = append(entries, entryFromTitle(t, in, now))
		}
		return mergeEntries(snap, entries), nil
	}
	fresh, err := s.storeJoined(ctx, fresh, now)
	if err != nil {
		return nil, err
	}
	// The stored titles join the evaluation as stored.
	in := newInterner()
	entries := make([]*entry, 0, len(fresh)+len(pluginFresh))
	for _, t := range fresh {
		entries = append(entries, entryFromTitle(t, in, now))
	}
	for _, t := range pluginFresh {
		entries = append(entries, entryFromTitle(t, in, now))
	}
	return mergeEntries(snap, entries), nil
}

// resolveRuleRefs completes rule refs: names for local matching, ids for
// pushdown.
func (s *Service) resolveRuleRefs(ctx context.Context, rules []*rule, lookupFailed func(string, ...any)) {
	for _, r := range rules {
		if r.class != classRefs {
			continue
		}
		kind := map[string]string{"keyword": "keyword", "person": "person", "studio": "company",
			"network": "network", "collection": "collection", "watchProvider": "watchProvider"}[r.field]
		region := s.region(r.region)
		for i, rf := range r.refs {
			if rf.ID > 0 && rf.Name != "" {
				continue
			}
			// Local matching needs ids for people/collections and names
			// for keywords/studios/networks.
			if !s.api.configured() {
				needs := (r.field == "person" || r.field == "collection" || r.field == "watchProvider") && rf.ID <= 0
				needs = needs || ((r.field == "keyword" || r.field == "studio" || r.field == "network") && rf.Name == "")
				if needs {
					lookupFailed("%s %q can't be looked up without TMDB", r.field, firstNonEmpty(rf.Name, strconv.FormatInt(rf.ID, 10)))
				}
				continue
			}
			got, err := s.names.resolve(ctx, kind, ref{ID: rf.ID, Name: rf.Name}, region)
			if err != nil {
				// These rules already have the ID they use for membership.
				// The failed lookup was only for a display name.
				if rf.ID <= 0 || r.field == "keyword" || r.field == "studio" || r.field == "network" {
					lookupFailed("couldn't find the %s %q on TMDB: %v", r.field, firstNonEmpty(rf.Name, strconv.FormatInt(rf.ID, 10)), err)
				}
				continue
			}
			got.Role = rf.Role
			r.refs[i] = got
		}
	}
}

// TMDB discover can test cast and crew membership, but cannot tell
// directors and writers apart from other crew, or combine different roles
// in one person filter. Combined credits retain the exact job.
func needsPersonCredits(r *rule) bool {
	if r.field != "person" || len(r.refs) == 0 || (r.op != "is" && r.op != "in") {
		return false
	}
	role := r.refs[0].Role
	return slices.ContainsFunc(r.refs, func(person ref) bool {
		return person.Role != role || person.Role == "director" || person.Role == "writer"
	})
}

func (s *Service) personRuleTitles(ctx context.Context, r *rule, lookupFailed func(string, ...any)) []core.Title {
	credits := make([]map[core.RatingKey]bool, len(r.refs))
	titles := map[core.RatingKey]core.Title{}
	for i, person := range r.refs {
		if person.ID <= 0 {
			continue
		}
		role := person.Role
		if role == "" {
			role = "any"
		}
		items, _, err := s.api.personCredits(ctx, person.ID, role)
		if err != nil {
			lookupFailed("TMDB credits for %s: %v", firstNonEmpty(person.Name, strconv.FormatInt(person.ID, 10)), err)
			continue
		}
		credits[i] = make(map[core.RatingKey]bool, len(items))
		for _, title := range items {
			credits[i][title.Key] = true
			titles[title.Key] = title
		}
	}
	var out []core.Title
	for key, title := range titles {
		if setOp(r.op, len(credits), func(i int) bool { return credits[i][key] }) {
			out = append(out, title)
		}
	}
	slices.SortFunc(out, func(a, b core.Title) int { return cmp.Compare(a.Key, b.Key) })
	return out
}

// pushdown queries TMDB discover for the rules the mirror only partly
// knows. It returns the titles found and, per title, the exact rules the query
// guarantees.
func (s *Service) pushdown(ctx context.Context, sp *core.CollectionSpec, rules []*rule, now time.Time, lookupFailed func(string, ...any)) ([]core.Title, map[core.RatingKey]map[*rule]bool) {
	var detail []*rule
	for _, r := range rules {
		if r.detailOnly() && !r.personal() {
			detail = append(detail, r)
		}
	}
	assured := map[core.RatingKey]map[*rule]bool{}
	if len(detail) == 0 {
		return nil, assured
	}
	want := wantFor(sp)
	var out []core.Title
	for _, r := range detail {
		if !needsPersonCredits(r) {
			continue
		}
		for _, title := range s.personRuleTitles(ctx, r, lookupFailed) {
			if sp.MediaType != MediaMixed && sp.MediaType != string(title.Type) {
				continue
			}
			if assured[title.Key] == nil {
				assured[title.Key] = map[*rule]bool{}
			}
			assured[title.Key][r] = true
			out = append(out, title)
		}
	}
	run := func(kind string, q url.Values, covers []*rule) {
		if q.Get("sort_by") == "" {
			q.Set("sort_by", discoverSort(sp.Sort, kind))
		}
		items, _, err := s.api.discover(ctx, kind, q, want, pagesFor(want))
		if err != nil {
			lookupFailed("TMDB discover: %v", err)
			var partial *partialListError
			if !errors.As(err, &partial) {
				return
			}
		}
		for _, t := range items {
			m := assured[t.Key]
			if m == nil {
				m = map[*rule]bool{}
				assured[t.Key] = m
			}
			for _, r := range covers {
				m[r] = true
			}
			out = append(out, t)
		}
	}
	for _, kind := range kindsFor(sp.MediaType) {
		if sp.Match == MatchAny {
			for _, r := range detail {
				q := url.Values{}
				if s.translate(ctx, r, kind, q) {
					run(kind, q, []*rule{r})
				}
			}
			continue
		}
		q := url.Values{}
		var covers []*rule
		ok := true
		for _, r := range rules {
			if r.personal() || needsPersonCredits(r) {
				continue
			}
			extra := url.Values{}
			okRule, exact := s.translateDiscover(ctx, r, kind, extra, now)
			switch {
			case !okRule:
				if r.detailOnly() {
					ok = false // TMDB can't express it for this kind
				}
			case mergeParams(q, extra):
				if exact {
					covers = append(covers, r)
				}
			}
		}
		if ok && len(covers) > 0 {
			run(kind, q, covers)
		}
	}
	return out, assured
}

func discoverSort(mode, kind string) string {
	switch mode {
	case "rating":
		return "vote_average.desc"
	case "released":
		if kind == "tv" {
			return "first_air_date.desc"
		}
		return "primary_release_date.desc"
	}
	return "popularity.desc"
}

// translateDiscover adds a rule's TMDB discover equivalent to q and reports
// whether q was narrowed (ok) and whether TMDB's filter is exact enough to
// skip local evaluation (exact). TV air_date bounds narrow /discover/tv to
// shows with an episode in the window, while local SQL enforces regular-season
// premiere and latest-episode semantics (exact=false).
func (s *Service) translateDiscover(ctx context.Context, r *rule, kind string, q url.Values, now time.Time) (ok bool, exact bool) {
	if r.airDateRule() {
		if kind != "tv" {
			return false, false
		}
		day := func(t time.Time) string { return t.UTC().Format("2006-01-02") }
		var lo, hi string
		switch r.op {
		case "within":
			lo, hi = day(now.Add(-r.within)), day(now)
		case "gte":
			from := r.from.at(now)
			if from.After(now) {
				return false, false
			}
			lo, hi = day(from), day(now)
		case "lte":
			to := r.to.at(now)
			if to.After(now) {
				to = now
			}
			hi = day(to)
		case "between":
			from, to := r.from.at(now), r.to.at(now)
			if to.After(now) {
				to = now
			}
			if from.After(to) {
				return false, false
			}
			lo, hi = day(from), day(to)
		default:
			return false, false
		}
		if lo != "" {
			q.Set("air_date.gte", lo)
		}
		if hi != "" {
			q.Set("air_date.lte", hi)
		}
		return true, false
	}
	if r.field == "released" {
		from, to := r.from.at(now), r.to.at(now)
		if r.op == "within" {
			from, to = now.Add(-r.within), now
		}
		// Discover compares days. Evaluate the instant against the same build
		// clock after joining the results to the catalogue.
		if !from.IsZero() {
			q.Set(discoverReleaseKey(kind, "gte"), from.UTC().Format("2006-01-02"))
		}
		if !to.IsZero() {
			q.Set(discoverReleaseKey(kind, "lte"), to.UTC().Format("2006-01-02"))
		}
		return true, false
	}
	ok = s.translate(ctx, r, kind, q)
	// Zero is unknown for both fields. The response has the values needed
	// to check presence and the comparison together.
	return ok, ok && r.field != "rating" && r.field != "votes"
}

func discoverReleaseKey(kind, bound string) string {
	if kind == "tv" {
		return "first_air_date." + bound
	}
	return "primary_release_date." + bound
}

// translate adds a rule's TMDB discover equivalent to q. It reports false
// when discover cannot express the rule exactly for kind.
func (s *Service) translate(ctx context.Context, r *rule, kind string, q url.Values) bool {
	join := func(op string) string {
		if op == "in" {
			return "|"
		}
		return ","
	}
	ids := func() ([]string, bool) {
		var out []string
		for _, rf := range r.refs {
			if rf.ID <= 0 {
				return nil, false
			}
			out = append(out, strconv.FormatInt(rf.ID, 10))
		}
		return out, len(out) > 0
	}
	switch r.field {
	case "genre":
		var gids []string
		for _, g := range r.tags {
			id, ok := s.api.genreID(ctx, kind, g)
			if !ok {
				return false
			}
			gids = append(gids, strconv.Itoa(id))
		}
		switch r.op {
		case "is", "in":
			q.Set("with_genres", strings.Join(gids, join(r.op)))
		default:
			q.Set("without_genres", strings.Join(gids, ","))
		}
		return true
	case "keyword", "studio":
		list, ok := ids()
		if !ok {
			return false
		}
		param := map[string]string{"keyword": "keywords", "studio": "companies"}[r.field]
		switch r.op {
		case "is", "in":
			q.Set("with_"+param, strings.Join(list, join(r.op)))
		default:
			q.Set("without_"+param, strings.Join(list, ","))
		}
		return true
	case "person":
		if kind != "movie" || (r.op != "is" && r.op != "in") || needsPersonCredits(r) {
			return false
		}
		list, ok := ids()
		if !ok {
			return false
		}
		param := "with_people"
		role := ""
		for _, rf := range r.refs {
			role = rf.Role
		}
		switch role {
		case "cast":
			param = "with_cast"
		case "director", "writer", "crew":
			param = "with_crew"
		}
		q.Set(param, strings.Join(list, join(r.op)))
		return true
	case "network":
		if kind != "tv" || (r.op != "is" && r.op != "in") {
			return false
		}
		list, ok := ids()
		if !ok {
			return false
		}
		q.Set("with_networks", strings.Join(list, join(r.op)))
		return true
	case "runtime":
		switch r.op {
		case "gte":
			q.Set("with_runtime.gte", ftoa(max(1, r.nums[0])))
		case "lte":
			// Discover does not include runtimes in its response. Require a
			// positive runtime upstream before trusting the comparison.
			q.Set("with_runtime.gte", "1")
			q.Set("with_runtime.lte", ftoa(r.nums[0]))
		case "between":
			q.Set("with_runtime.gte", ftoa(max(1, r.nums[0])))
			q.Set("with_runtime.lte", ftoa(r.nums[1]))
		default:
			return false
		}
		return true
	case "rating", "votes":
		param := map[string]string{"rating": "vote_average", "votes": "vote_count"}[r.field]
		switch r.op {
		case "gte":
			q.Set(param+".gte", ftoa(r.nums[0]))
		case "lte":
			q.Set(param+".lte", ftoa(r.nums[0]))
		case "between":
			q.Set(param+".gte", ftoa(r.nums[0]))
			q.Set(param+".lte", ftoa(r.nums[1]))
		default:
			return false
		}
		return true
	case "year", "decade":
		step := 1.0
		if r.field == "decade" {
			step = 10
		}
		var lo, hi float64
		hasLo, hasHi := false, false
		switch r.op {
		case "gte":
			lo, hasLo = math.Ceil(r.nums[0]/step)*step, true
		case "lte":
			hi, hasHi = math.Floor(r.nums[0]/step)*step+step-1, true
		case "between":
			lo, hasLo = math.Ceil(r.nums[0]/step)*step, true
			hi, hasHi = math.Floor(r.nums[1]/step)*step+step-1, true
		case "is":
			if len(r.nums) != 1 {
				return false
			}
			lo = math.Round(r.nums[0]/step) * step
			if !matchNumber(r.op, r.nums, lo, true) {
				return false // No year or decade has this value.
			}
			hi = lo + step - 1
			hasLo, hasHi = true, true
		default:
			return false
		}
		if hasLo && (lo < 1 || lo > 9999) || hasHi && (hi < 1 || hi > 9999) || hasLo && hasHi && lo > hi {
			return false
		}
		if hasLo {
			q.Set(discoverReleaseKey(kind, "gte"), fmt.Sprintf("%04.0f-01-01", lo))
		}
		if hasHi {
			q.Set(discoverReleaseKey(kind, "lte"), fmt.Sprintf("%04.0f-12-31", hi))
		}
		return true
	case "language":
		if r.op != "is" && r.op != "in" {
			return false
		}
		if r.op == "is" && len(r.tags) > 1 {
			return false
		}
		q.Set("with_original_language", strings.Join(r.tags, "|"))
		return true
	case "country":
		if r.op != "is" && r.op != "in" {
			return false
		}
		var codes []string
		for _, c := range r.tags {
			code := countryCode(c)
			if code == "" {
				return false
			}
			codes = append(codes, code)
		}
		if r.op == "is" && len(codes) > 1 {
			return false
		}
		q.Set("with_origin_country", strings.Join(codes, "|"))
		return true
	case "contentRating":
		if kind != "movie" {
			return false
		}
		// TMDB discover filters US film certifications, so a level is
		// pushed down as its US film label (its key). "Not rated" is
		// evaluated locally only.
		var labels []string
		for _, t := range r.tags {
			l := contentrating.EnforceLevelOf(t)
			if l == contentrating.Unrated {
				return false
			}
			labels = append(labels, l.Key())
		}
		switch r.op {
		case "lte", "gte":
			q.Set("certification."+r.op, labels[0])
		case "is", "in":
			if r.op == "is" && len(labels) > 1 {
				return false
			}
			q.Set("certification", strings.Join(labels, "|"))
		default:
			return false
		}
		q.Set("certification_country", "US")
		return true
	case "watchProvider":
		if r.op != "is" && r.op != "in" {
			return false
		}
		list, ok := ids()
		if !ok {
			return false
		}
		q.Set("with_watch_providers", strings.Join(list, "|"))
		q.Set("watch_region", s.region(r.region))
		q.Set("with_watch_monetization_types", "flatrate|free|ads")
		return true
	}
	return false
}

func ftoa(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func countryCode(c string) string {
	up := strings.ToUpper(strings.TrimSpace(c))
	if len(up) == 2 {
		return up
	}
	return countryCodesByName[up]
}

// providerSet lists what a watch-provider rule's services stream, from
// TMDB discover (the most popular titles first).
func (s *Service) providerSet(ctx context.Context, sp *core.CollectionSpec, r *rule, include bool, rules []*rule, warn func(string, ...any)) (map[core.RatingKey]bool, []core.Title, bool) {
	set := map[core.RatingKey]bool{}
	if !s.api.configured() {
		warn("watch-provider rules need TMDB, which is not configured")
		return set, nil, false
	}
	var all []core.Title
	complete := true
	for _, kind := range kindsFor(sp.MediaType) {
		q := url.Values{}
		if !s.translate(ctx, &rule{field: "watchProvider", op: "in", refs: r.refs, region: r.region}, kind, q) {
			complete = false
			continue
		}
		if include && (r.op == "is" || r.op == "in") && sp.Match == MatchAll {
			for _, other := range rules {
				if other.airDateRule() {
					extra := url.Values{}
					if ok, _ := s.translateDiscover(ctx, other, kind, extra, s.now()); ok {
						mergeParams(q, extra)
					}
				}
			}
		}
		q.Set("sort_by", "popularity.desc")
		items, _, err := s.api.discover(ctx, kind, q, 400, 20)
		if err != nil {
			complete = false
			warn("TMDB watch providers: %v", err)
			var partial *partialListError
			if !errors.As(err, &partial) {
				continue
			}
		}
		for _, t := range items {
			set[t.Key] = true
		}
		all = append(all, items...)
	}
	return set, all, complete
}

// personalRules are the per-user parts of a built collection.
type personalRules struct {
	include, exclude []*rule
	// any: the spec matches "any", so a member passes when it met a shared
	// rule at build time (it is not in unshared) or meets any include rule.
	any      bool
	unshared map[core.RatingKey]bool
}

// filterForUser applies a user's library access, content-rating limit and
// personal rules (watched, in progress) to built members.
func (s *Service) filterForUser(ctx context.Context, keys []core.RatingKey, pr personalRules, user *core.User, snap *snapshot) []core.RatingKey {
	return s.filterForUserWithStatuses(ctx, keys, pr, user, snap, nil, false)
}

func (s *Service) filterForUserWithStatuses(ctx context.Context, keys []core.RatingKey, pr personalRules, user *core.User, snap *snapshot, preloaded map[core.RatingKey]core.WatchStatus, preloadedOK bool) []core.RatingKey {
	max := ""
	allowedLibs := false
	if user != nil {
		max = user.MaxContentRating
		allowedLibs = !user.IsOwner && len(user.AllowedLibraries) > 0
	}
	include, exclude := pr.include, pr.exclude
	personal := len(include)+len(exclude) > 0
	var exposure *libraryfilter.Filter
	if vp, ok := s.cat.(interface{ VisibilityFilter() *libraryfilter.Filter }); ok {
		if f := vp.VisibilityFilter(); f != nil && !f.Passive() {
			exposure = f
		}
	}
	var pluginAllowed map[core.RatingKey]bool
	checkPlugins := user != nil && !user.IsOwner && s.pluginMemberAccess != nil
	if checkPlugins {
		_, pluginKeys := splitPluginKeys(keys)
		checkPlugins = len(pluginKeys) > 0
		if checkPlugins {
			pluginAllowed, _ = s.pluginMemberAccess(ctx, user, pluginKeys)
		}
	}
	if max == "" && !personal && exposure == nil && !allowedLibs && !checkPlugins {
		return keys
	}
	var statuses map[core.RatingKey]core.WatchStatus
	if preloadedOK {
		statuses = preloaded
	} else if st := s.stateDep(); personal && user != nil && st != nil {
		if m, err := st.GetMany(ctx, user.ID, keys); err == nil {
			statuses = m
		} else {
			s.log.Debug("collections: watch state", "err", err)
			return nil
		}
	}
	if statuses == nil {
		statuses = map[core.RatingKey]core.WatchStatus{} // nothing watched
	}
	var allowedMovie, allowedShow bool
	if allowedLibs {
		allowedMovie = user.AllowsLibrary(core.LibraryMovies)
		allowedShow = user.AllowsLibrary(core.LibraryShows)
		if s.librarySections != nil {
			for id, typ := range s.librarySections(ctx) {
				if !user.AllowsLibrary(core.LibraryID(id)) {
					continue
				}
				switch typ {
				case core.TypeMovie:
					allowedMovie = true
				case core.TypeShow:
					allowedShow = true
				}
			}
		}
	}
	ec := &evalCtx{now: s.now(), status: statuses}
	out := make([]core.RatingKey, 0, len(keys))
	for _, k := range keys {
		var e *entry
		if snap != nil {
			e = snap.entries[k]
		}
		if k.IsPluginKey() && checkPlugins && !pluginAllowed[k] {
			continue
		}
		if allowedLibs {
			if k.IsPluginKey() {
				if !checkPlugins && (e == nil || e.libraryID == 0 || !user.AllowsLibrary(e.libraryID)) {
					continue
				}
			} else if k.Kind() == core.KindMovie {
				if !allowedMovie {
					continue
				}
			} else if !allowedShow {
				continue
			}
		}
		if !k.IsPluginKey() && exposure != nil && e != nil {
			t := e.card()
			if exposure.Hidden(ctx, &t) {
				continue
			}
		}
		// A member the catalogue no longer has has no known rating, and an
		// unknown rating exceeds every limit.
		if max != "" && (e == nil || contentrating.EnforceExceeds(e.enforcementRating(), max)) {
			continue
		}
		if personal {
			if e == nil {
				e = &entry{key: k}
			}
			ok := true
			if pr.any {
				ok = !pr.unshared[k]
				for _, r := range include {
					if ok {
						break
					}
					ok = r.match(e, ec)
				}
			} else {
				for _, r := range include {
					if !r.match(e, ec) {
						ok = false
						break
					}
				}
			}
			for _, r := range exclude {
				if ok && r.match(e, ec) {
					ok = false
				}
			}
			if !ok {
				continue
			}
		}
		out = append(out, k)
	}
	return out
}
