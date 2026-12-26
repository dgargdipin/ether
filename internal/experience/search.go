package experience

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const (
	// DescriptiveSearchWaitBound caps how long a live search request waits for
	// AI descriptive results before returning partial AI or keyword results.
	DescriptiveSearchWaitBound = 750 * time.Millisecond
	// DescriptiveSearchSettleDelay holds an uncached descriptive query briefly
	// so search-as-you-type prefixes are superseded before starting an AI job.
	DescriptiveSearchSettleDelay = 200 * time.Millisecond
)

// Search resolves title, people and optional discovery searches for the viewer's libraries.
type Search struct {
	Visibility   Visibility
	Vibe         VibeSearch
	Natural      func(context.Context, *core.User, string, int) ([]core.Title, bool)
	Catalog      func(context.Context, string, []core.MediaType, int) ([]core.Title, error)
	PeopleTitles func(context.Context, *core.User, string, int) ([]core.Title, error)
	// Unrestricted is a trusted host policy capability. Nil uses the
	// restricted, inherited-policy and availability path.
	Unrestricted func(*core.User) bool
	// Familiar, when set, reports the viewer's affinity (core.AffinityViewer
	// or core.AffinityServer) with titles among keys; the catalogue ranks
	// those first among equal matches.
	Familiar func(ctx context.Context, viewer *core.User, keys []core.RatingKey) map[core.RatingKey]int
	// Details reads in full the titles a candidate search returned partial
	// (core.SearchCandidates); nil when the catalogue cannot.
	Details func(context.Context, []core.Title) ([]core.Title, error)
	// PrefetchParents batches the inherited-policy reads for eligible child hits.
	PrefetchParents func(context.Context, []core.RatingKey)
	// CandidateParents reads local parent rows with the viewer's policy facts.
	CandidateParents func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]core.Title, error)

	// WaitBound overrides DescriptiveSearchWaitBound when > 0.
	WaitBound time.Duration
	// SettleDelay overrides DescriptiveSearchSettleDelay when > 0; negative disables settle delay.
	SettleDelay time.Duration

	indexedTitles func(context.Context, *core.User, string, []core.MediaType, int) ([]core.Title, error)
	indexedReady  func(context.Context) (bool, error) // whether indexedTitles can answer yet; nil means yes
	gate          *descriptiveGate
}

type descriptiveFlightKey struct {
	viewer int64
	client string
}

type descriptiveFlight struct {
	query      string
	ctx        context.Context
	cancel     context.CancelFunc
	turn       context.Context
	stopTurn   func() bool
	viewer     *core.User
	controller core.DescriptiveSearchController
	refs       int
	pending    bool
	complete   bool
}

type descriptiveGate struct {
	active   atomic.Int64
	mu       sync.Mutex
	byClient map[descriptiveFlightKey]*descriptiveFlight
}

var fallbackDescriptiveGate = newDescriptiveGate()

func newDescriptiveGate() *descriptiveGate {
	return &descriptiveGate{byClient: map[descriptiveFlightKey]*descriptiveFlight{}}
}

func normalizeSearchQuery(query string) string {
	return strings.Join(strings.Fields(strings.ToLower(query)), " ")
}

func searchViewerID(viewer *core.User) int64 {
	if viewer == nil {
		return 0
	}
	return viewer.ID
}

func (g *descriptiveGate) supersede(ctx context.Context, viewer *core.User, query string) {
	if g.active.Load() == 0 || ctx.Err() != nil {
		return
	}
	key := descriptiveFlightKey{viewer: searchViewerID(viewer), client: core.SearchClientFrom(ctx)}
	norm := normalizeSearchQuery(query)
	g.mu.Lock()
	defer g.mu.Unlock()
	turn := core.SearchTurnLifetime(ctx)
	if cur := g.byClient[key]; ctx.Err() == nil && (turn == nil || turn.Err() == nil) && cur != nil && cur.query != norm {
		g.drop(key, cur, true)
	}
}

func (g *descriptiveGate) enter(ctx context.Context, viewer *core.User, query string, ctrl core.DescriptiveSearchController) (context.Context, context.Context, func(string)) {
	key := descriptiveFlightKey{viewer: searchViewerID(viewer), client: core.SearchClientFrom(ctx)}
	norm := normalizeSearchQuery(query)
	turn := core.SearchTurnLifetime(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	if ctx.Err() != nil || (turn != nil && turn.Err() != nil) {
		return ctx, nil, func(string) {}
	}
	entry := g.byClient[key]
	if entry == nil || entry.query != norm || entry.turn != turn {
		if entry != nil {
			g.drop(key, entry, true)
		}
		slotCtx, cancel := context.WithCancel(context.Background())
		entry = &descriptiveFlight{query: norm, ctx: slotCtx, cancel: cancel, turn: turn, viewer: viewer, controller: ctrl}
		g.byClient[key] = entry
		g.active.Add(1)
		if turn != nil {
			entry.stopTurn = context.AfterFunc(turn, func() {
				g.mu.Lock()
				defer g.mu.Unlock()
				g.drop(key, entry, true)
			})
		}
	}
	entry.refs++
	readCtx := core.WithDescribeSubscription(ctx, entry.ctx, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		entry.complete = true
		if entry.refs == 0 {
			g.drop(key, entry, false)
		}
	})
	return readCtx, entry.ctx, func(state string) {
		g.mu.Lock()
		defer g.mu.Unlock()
		entry.refs--
		if state != "" {
			entry.pending = describePending(state)
		}
		if entry.refs == 0 && (entry.complete || !entry.pending) {
			g.drop(key, entry, false)
		}
	}
}

// drop removes only this generation. The controller may cancel a shared job
// only after the last client has left it. Callers hold g.mu.
func (g *descriptiveGate) drop(key descriptiveFlightKey, entry *descriptiveFlight, superseded bool) {
	if g.byClient[key] != entry {
		return
	}
	delete(g.byClient, key)
	defer g.active.Add(-1)
	if entry.stopTurn != nil {
		entry.stopTurn()
	}
	entry.cancel()
	if !superseded || entry.complete || entry.controller == nil {
		return
	}
	for key2, other := range g.byClient {
		if key2.viewer == key.viewer && other.query == entry.query {
			return
		}
	}
	entry.controller.CancelDescribeSearch(entry.viewer, entry.query)
}

func describePending(state string) bool {
	return state == "partial" || state == "pending"
}

func (s Search) flightGate() *descriptiveGate {
	if s.gate != nil {
		return s.gate
	}
	return fallbackDescriptiveGate
}

// FamiliarFrom adapts a watch-state store to Search.Familiar; nil when the
// store cannot report it.
func FamiliarFrom(st any) func(context.Context, *core.User, []core.RatingKey) map[core.RatingKey]int {
	src, ok := st.(FamiliarSource)
	if !ok || src == nil {
		return nil
	}
	return func(ctx context.Context, viewer *core.User, keys []core.RatingKey) map[core.RatingKey]int {
		known, err := src.Familiar(ctx, viewer.ID, keys)
		if err != nil {
			return nil
		}
		return known
	}
}

// withViewer attaches the viewer's search affinity to ctx.
func (s Search) withViewer(ctx context.Context, viewer *core.User) context.Context {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s.Familiar == nil || viewer == nil {
		return ctx
	}
	return core.WithSearchAffinity(ctx, func(ctx context.Context, keys []core.RatingKey) map[core.RatingKey]int {
		return s.Familiar(ctx, viewer, keys)
	})
}

// mergeRankedSearchTitles keeps the entire winning row for each scoped key.
// Source order breaks ties between otherwise equally ranked rows for one key.
func mergeRankedSearchTitles(ctx context.Context, groups ...[]core.Title) []core.Title {
	var out []core.Title
	at := make(map[core.RatingKey]int)
	for _, group := range groups {
		for _, title := range group {
			if idx, ok := at[title.Key]; ok {
				if compareRankedSearchTitles(title, out[idx]) < 0 {
					out[idx] = title
				}
				continue
			}
			at[title.Key] = len(out)
			out = append(out, title)
		}
	}
	slices.SortFunc(out, compareRankedSearchTitles)
	out, _ = frontend.MergeSearchTitleIdentities(nil, out)
	return out
}

func compareRankedSearchTitles(a, b core.Title) int {
	if c := cmp.Compare(b.SearchScore, a.SearchScore); c != 0 {
		return c
	}
	if c := cmp.Compare(b.Popularity, a.Popularity); c != 0 {
		return c
	}
	return cmp.Compare(a.Key, b.Key)
}

func titleWindowCoversWeakPeople(items []core.Title, want int) bool {
	return want > 0 && len(items) >= want && items[want-1].SearchScore >= 0.50
}

func (s Search) peopleTitlesFor(ctx context.Context, viewer *core.User, query string, types []core.MediaType, want int, titleHits []core.Title, restricted bool, allowed map[core.MediaType]bool) ([]core.Title, error) {
	if s.PeopleTitles == nil {
		return nil, nil
	}
	pctx := core.WithSearchTypes(ctx, types)
	if titleWindowCoversWeakPeople(titleHits, want) {
		pctx = core.WithExactPeopleOnly(pctx)
	}
	raw, err := s.PeopleTitles(pctx, viewer, query, want)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	if !restricted {
		return s.filterCandidates(ctx, viewer, raw, allowed, len(allowed) > 0), nil
	}
	return s.visibleCandidates(ctx, viewer, raw, allowed), nil
}

// visibleCandidates checks a ranking window in one availability read. The
// playback and inherited series policy still apply to each surviving title.
func (s Search) visibleCandidates(ctx context.Context, viewer *core.User, raw []core.Title, types map[core.MediaType]bool) []core.Title {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if len(types) > 0 {
		raw = slices.DeleteFunc(slices.Clone(raw), func(t core.Title) bool { return !types[t.Type] })
	}
	ctx, eligible := s.Visibility.AdmitTitles(ctx, viewer, raw)
	available := s.Visibility.Available(ctx, viewer, eligible)
	vis := s.Visibility
	var parents []core.RatingKey
	for _, title := range available {
		if title.ShowKey != 0 {
			parents = append(parents, title.ShowKey)
		}
	}
	if len(parents) > 0 {
		var rows map[core.RatingKey]core.Title
		if core.SearchCandidatesFrom(ctx) != nil && s.CandidateParents != nil {
			rows, _ = s.CandidateParents(ctx, viewer, parents)
		}
		if rows != nil {
			get := vis.GetTitle
			vis.GetTitle = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
				if parent, ok := rows[key]; ok {
					return &parent, nil
				}
				// Missing, pinned and provider-only parents retain their
				// existing lookup and policy.
				if get == nil {
					return nil, core.ErrNotFound
				}
				return get(ctx, key)
			}
		} else if s.PrefetchParents != nil {
			s.PrefetchParents(ctx, parents)
		}
	}
	return slices.DeleteFunc(available, func(title core.Title) bool {
		return title.ShowKey != 0 && !vis.Playable(ctx, viewer, &title)
	})
}

// Find is an explicit search: catalogue rules the owner limited to browsing
// do not apply, so those titles can still be found.
func (s Search) Find(ctx context.Context, viewer *core.User, query string, types []core.MediaType, limit int) ([]core.Title, error) {
	// Local catalogue reads run to completion under the caller's context:
	// a slow search must answer with its real results or fail, never with
	// an empty page. Only the supplemental natural-language read keeps
	// the short budget, since keyword results already answer without it.
	items, err := s.findTitles(ctx, viewer, query, types, limit)
	if frontend.IsIncompleteSearchRead(err) || s.Natural == nil || len(types) == 0 || strings.TrimSpace(query) == "" ||
		catalog.IsExternalTitleSearch(query) || catalog.IsPersonIDSearch(query) || HasPersonOrTitleMatch(items) || namesTitle(query, items) {
		return items, err
	}
	suppCtx, cancel := frontend.SearchBudget(ctx)
	defer cancel()
	natural := frontend.StartSearchRead(suppCtx, func(ctx context.Context) []core.Title {
		return s.naturalTitles(ctx, viewer, query, types, limit)
	})
	found := frontend.ReadSearchResult(suppCtx, natural)
	if len(found) == 0 && err != nil {
		return items, err
	}
	items, _ = frontend.MergeSearchTitleIdentities(found, items)
	if limit > 0 {
		items = items[:min(len(items), limit)]
	}
	return items, nil
}

func (s Search) naturalTitles(ctx context.Context, viewer *core.User, query string, types []core.MediaType, limit int) []core.Title {
	ctx = s.withViewer(core.WithExplicitSearch(core.WithCatalogViewer(fullSearch(ctx), viewer)), viewer)
	items, ok := s.Natural(ctx, viewer, query, limit)
	if !ok {
		return nil
	}
	allowed := make(map[core.MediaType]bool, len(types))
	for _, typ := range types {
		allowed[typ] = true
	}
	if s.Unrestricted != nil && s.Unrestricted(viewer) {
		return s.filterCandidates(ctx, viewer, items, allowed, len(allowed) > 0)
	}
	return s.visibleCandidates(ctx, viewer, items, allowed)
}

func (s Search) findTitles(ctx context.Context, viewer *core.User, query string, types []core.MediaType, limit int) ([]core.Title, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if strings.TrimSpace(query) == "" || len(types) == 0 {
		return nil, nil
	}
	if s.indexedTitles != nil {
		if s.indexedReady == nil {
			return s.indexedTitles(ctx, viewer, query, types, limit)
		}
		ready, err := s.indexedReady(ctx)
		if err != nil {
			return nil, err
		}
		if ready {
			return s.indexedTitles(ctx, viewer, query, types, limit)
		}
	}
	if s.Catalog == nil {
		return nil, nil
	}
	ctx = s.withViewer(core.WithExplicitSearch(ctx), viewer)
	externalID := catalog.IsExternalTitleSearch(query)
	allowed := make(map[core.MediaType]bool, len(types))
	for _, typ := range types {
		allowed[typ] = true
	}
	want := limit
	if want <= 0 {
		want = 20
	}
	if catalog.IsPersonIDSearch(query) {
		items, err := s.Catalog(catalog.WithPersonSearchCandidates(ctx), query, types, catalog.PersonSearchCandidateLimit)
		if err != nil {
			return nil, err
		}
		filtered := s.visibleCandidates(ctx, viewer, items, allowed)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !catalog.PersonSearchCandidatesRequested(ctx) {
			want = min(want, catalog.PersonSearchLimit)
		}
		return filtered[:min(want, len(filtered))], nil
	}
	unrestricted := s.Unrestricted != nil && s.Unrestricted(viewer)
	shortOwnerCards := core.SearchLocalOnly(ctx) && core.SearchSummaryFacts(ctx) && viewer != nil && viewer.IsOwner && core.IsShortSearch(query)
	type titleRead struct {
		items []core.Title
		err   error
	}
	catalogue := frontend.StartSearchRead(ctx, func(ctx context.Context) titleRead {
		fetch := want
		if !unrestricted && !externalID && !shortOwnerCards && want <= math.MaxInt/3 {
			fetch = want * 3
		}
		for retry := false; ; retry = true {
			if err := ctx.Err(); err != nil {
				return titleRead{err: err}
			}
			raw, err := s.Catalog(ctx, query, types, fetch)
			if err != nil {
				if retry {
					err = fmt.Errorf("%w: title backfill: %w", frontend.ErrIncompleteSearchRead, err)
				}
				return titleRead{err: err}
			}
			var visible []core.Title
			if unrestricted {
				visible = s.filterCandidates(ctx, viewer, raw, allowed, false)
			} else {
				visible = s.visibleCandidates(ctx, viewer, raw, allowed)
			}
			if err := ctx.Err(); err != nil {
				return titleRead{err: err}
			}
			// Only the unfiltered response tells us whether the reader
			// exhausted its prefix. A full but mostly hidden prefix needs
			// another read, including for local-only cards.
			if externalID || len(raw) < fetch || len(mergeRankedSearchTitles(ctx, visible)) >= want || fetch == math.MaxInt {
				return titleRead{items: visible}
			}
			fetch += min(fetch, math.MaxInt-fetch)
		}
	})
	var people <-chan titleRead
	if !externalID && s.PeopleTitles != nil {
		people = frontend.StartSearchRead(ctx, func(ctx context.Context) titleRead {
			items, err := s.peopleTitlesFor(ctx, viewer, query, types, want, nil, !unrestricted, allowed)
			return titleRead{items, err}
		})
	}
	local, localErr := frontend.AwaitSearchRead(ctx, catalogue)
	// A cancelled search or a failed backfill cannot be replaced by a
	// supplemental result. An absent worker result is handled at the merge.
	if err := cmp.Or(ctx.Err(), local.err); frontend.IsIncompleteSearchRead(err) {
		return nil, err
	}
	var credited titleRead
	var creditedErr error
	if people != nil {
		credited, creditedErr = frontend.AwaitSearchRead(ctx, people)
		if err := cmp.Or(ctx.Err(), credited.err); frontend.IsIncompleteSearchRead(err) {
			return nil, err
		}
		if titleWindowCoversWeakPeople(local.items, want) {
			credited.items = slices.DeleteFunc(slices.Clone(credited.items), func(t core.Title) bool {
				return t.SearchScore < PersonMatchScore
			})
		}
	}
	items := mergeRankedSearchTitles(ctx, local.items, credited.items)
	if !externalID {
		catalog.RankTitleNames(query, items)
	}
	if len(items) == 0 {
		// An incomplete or failed read is not evidence that nothing matches.
		if err := cmp.Or(local.err, credited.err, localErr, creditedErr, ctx.Err()); err != nil {
			return nil, err
		}
	}
	return items[:min(want, len(items))], nil
}

// fullSearch is ctx for a search that keeps its results: natural search
// caches what it resolves, so it never reads a candidate window.
func fullSearch(ctx context.Context) context.Context {
	if core.SearchCandidatesFrom(ctx) == nil {
		return ctx
	}
	return core.WithSearchCandidates(ctx, nil)
}

// TitleMatchScore is the catalogue relevance (core.Title.SearchScore) from
// which a keyword result is the title the viewer typed, give or take an
// article: such a title outranks a collection reading of the same words
// ("1917" is the film, not the films of 1917).
const TitleMatchScore = 0.96

// PersonMatchScore is the relevance floor of an exact or near-exact full-name
// person match in PeopleTitles: a viewer typing "brad pitt" gets that person's
// filmography immediately rather than waiting on descriptive AI search.
const PersonMatchScore = 0.935

// HasPersonOrTitleMatch reports whether keyword results contain an exact or
// near-exact title or person match.
func HasPersonOrTitleMatch(keyword []core.Title) bool {
	return slices.ContainsFunc(keyword, func(t core.Title) bool {
		return t.SearchScore >= PersonMatchScore
	})
}

// IsDescriptiveQuery classifies a search from its already-computed keyword
// results: any query of two or more words without a strong title or full-name
// person match is descriptive when AI descriptive search is configured.
func IsDescriptiveQuery(query string, keyword []core.Title, aiAvailable bool) bool {
	if !aiAvailable || core.IsShortSearch(query) || HasPersonOrTitleMatch(keyword) || namesTitle(query, keyword) {
		return false
	}
	return len(strings.Fields(query)) >= 2
}

// Resolve runs keyword search first to classify title vs descriptive queries.
// Title searches return immediately without starting AI work; descriptive
// queries wait up to DescriptiveSearchWaitBound and lead with AI items.
func (s Search) Resolve(ctx context.Context, viewer *core.User, query string, types []core.MediaType, limit int, collections bool) (SearchResults, error) {
	// Keyword search runs under the caller's context to completion (see
	// Find); descriptive, natural and static-collection reads are
	// supplemental and keep the short budget below.
	ctx = core.WithCatalogViewer(ctx, viewer)
	suppCtx, suppCancel := frontend.SearchBudget(ctx)
	defer suppCancel()
	if catalog.IsExternalTitleSearch(query) {
		s.flightGate().supersede(ctx, viewer, query)
		items, err := s.findTitles(ctx, viewer, query, types, limit)
		return SearchResults{Items: items}, err
	}
	ds, hasDescriptive := s.Vibe.Source.(core.DescriptiveSearcher)
	if hasDescriptive || s.Natural != nil {
		keyword, err := s.findTitles(ctx, viewer, query, types, limit)
		if err != nil {
			return SearchResults{}, err
		}
		out := SearchResults{Items: keyword}
		if !IsDescriptiveQuery(query, keyword, s.Natural != nil || ds.DescriptiveSearchAvailable()) || frontend.SearchSupplementNamesTitle(ctx) {
			s.flightGate().supersede(ctx, viewer, query)
			return out, nil
		}
		var natural <-chan []core.Title
		if s.Natural != nil {
			natural = frontend.StartSearchRead(suppCtx, func(ctx context.Context) []core.Title {
				return s.naturalTitles(ctx, viewer, query, types, limit)
			})
		}
		if hasDescriptive {
			type describedRead struct {
				collection *core.Collection
				items      []core.Title
				handled    bool
			}
			described := frontend.StartSearchRead(suppCtx, func(ctx context.Context) describedRead {
				collection, items, handled, _ := s.resolveDescriptive(ctx, viewer, query, types, collections, true)
				return describedRead{collection, items, handled}
			})
			ai := frontend.ReadSearchResult(suppCtx, described)
			if ai.handled {
				out.Collection = ai.collection
				out.CollectionSearch = true
				out.Items, out.AIItems = frontend.MergeSearchTitleIdentities(ai.items, keyword)
			}
		}
		if natural != nil {
			items := frontend.ReadSearchResult(suppCtx, natural)
			out.Items, _ = frontend.MergeSearchTitleIdentities(out.Items, items)
		}
		return out, nil
	}

	// Static collection sources retain their existing precedence.
	type vibeRead struct {
		collection *core.Collection
		items      []core.Title
		handled    bool
		err        error
	}
	readVibe := func() vibeRead {
		ch := frontend.StartSearchRead(suppCtx, func(ctx context.Context) vibeRead {
			collection, items, handled, err := s.Vibe.Find(ctx, viewer, query)
			return vibeRead{collection, items, handled, err}
		})
		return frontend.ReadSearchResult(suppCtx, ch)
	}
	if collections && s.Vibe.Source != nil {
		vibe := readVibe()
		if vibe.err != nil {
			return SearchResults{}, vibe.err
		}
		if vibe.handled {
			items, err := s.findTitles(ctx, viewer, query, types, limit)
			if frontend.IsIncompleteSearchRead(err) {
				return SearchResults{}, err
			}
			if err == nil && namesExactTitle(query, items) {
				vibe.items = items
			}
			vibe.items, _ = frontend.MergeSearchTitleIdentities(nil, vibe.items)
			return SearchResults{Collection: vibe.collection, Items: vibe.items, CollectionSearch: true}, nil
		}
	}
	items, err := s.findTitles(ctx, viewer, query, types, limit)
	if err == nil && len(items) == 0 && !collections && s.Vibe.Source != nil {
		vibe := readVibe()
		if vibe.err != nil {
			return SearchResults{}, vibe.err
		}
		if vibe.handled {
			vibe.items, _ = frontend.MergeSearchTitleIdentities(nil, vibe.items)
			return SearchResults{Collection: vibe.collection, Items: vibe.items, CollectionSearch: true}, nil
		}
	}
	return SearchResults{Items: items}, err
}

// Keyword preserves the catalogue's candidate window and applies title policy.
// For descriptive queries when AI is configured, it waits with the same bound
// and returns AI items matching types ahead of keyword hits.
func (s Search) Keyword(ctx context.Context, viewer *core.User, query string, types []core.MediaType, limit int) ([]core.Title, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	if len(types) == 0 {
		types = []core.MediaType{core.TypeMovie, core.TypeShow}
	}
	keyword, err := s.findTitles(ctx, viewer, query, types, limit)
	if err != nil {
		return nil, err
	}
	ds, ok := s.Vibe.Source.(core.DescriptiveSearcher)
	if !ok {
		return keyword, nil
	}
	if !IsDescriptiveQuery(query, keyword, ds.DescriptiveSearchAvailable()) {
		s.flightGate().supersede(ctx, viewer, query)
		return keyword, nil
	}
	suppCtx, suppCancel := frontend.SearchBudget(ctx)
	defer suppCancel()
	described := frontend.StartSearchRead(suppCtx, func(ctx context.Context) []core.Title {
		_, items, _, _ := s.resolveDescriptive(ctx, viewer, query, types, false, true)
		return items
	})
	aiItems := frontend.ReadSearchResult(suppCtx, described)
	if len(aiItems) == 0 {
		return keyword, nil
	}

	merged := mergeAIAndKeyword(aiItems, keyword)
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged, nil
}

func (s Search) resolveDescriptive(ctx context.Context, viewer *core.User, query string, types []core.MediaType, wantCollection, wait bool) (*core.Collection, []core.Title, bool, error) {
	ds, ok := s.Vibe.Source.(core.DescriptiveSearcher)
	if !ok || !ds.DescriptiveSearchAvailable() {
		return nil, nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	ctrl, _ := s.Vibe.Source.(core.DescriptiveSearchController)
	readCtx, slotCtx, release := s.flightGate().enter(ctx, viewer, query, ctrl)
	if slotCtx == nil {
		return nil, nil, false, ctx.Err()
	}
	var result core.DescriptiveResult
	defer func() { release(result.State) }()

	if ctrl == nil || !ctrl.DescribeCached(viewer, query) {
		settle := s.SettleDelay
		if settle == 0 {
			settle = DescriptiveSearchSettleDelay
		}
		if settle > 0 {
			timer := time.NewTimer(settle)
			select {
			case <-slotCtx.Done():
				timer.Stop()
				return nil, nil, false, nil
			case <-ctx.Done():
				timer.Stop()
				return nil, nil, false, ctx.Err()
			case <-timer.C:
			}
		}
	}
	if slotCtx.Err() != nil {
		return nil, nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}

	baseCtx := core.WithCatalogViewer(fullSearch(readCtx), viewer)
	if !wait {
		result, _ = ds.DescribeSearch(baseCtx, viewer, query, false)
		if result.State == "pending" || result.State == "partial" || result.State == "busy" {
			core.SearchPendingFrom(ctx).Mark()
		}
	} else {
		bound := s.WaitBound
		if bound <= 0 {
			bound = DescriptiveSearchWaitBound
		}
		// Subscribe before waiting so a timed-out HTTP request leaves
		// the shared job alive for the next request for this query.
		if ctrl != nil {
			result, _ = ds.DescribeSearch(baseCtx, viewer, query, false)
		}
		if ctrl == nil || describePending(result.State) {
			core.SearchPendingFrom(ctx).Mark()
			waitCtx, cancelWait := context.WithTimeout(baseCtx, bound)
			stop := context.AfterFunc(slotCtx, cancelWait)
			waited, _ := ds.DescribeSearch(waitCtx, viewer, query, true)
			stop()
			cancelWait()
			if waited.State != "" {
				result = waited
			} else if slotCtx.Err() == nil && ctx.Err() == nil {
				// A provisional answer may have been published during the wait.
				result, _ = ds.DescribeSearch(baseCtx, viewer, query, false)
			}
		}

	}
	if slotCtx.Err() != nil {
		return nil, nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}

	allowed := make(map[core.MediaType]bool, len(types))
	for _, typ := range types {
		allowed[typ] = true
		if typ == core.TypeShow {
			allowed[core.TypeEpisode] = true
		}
	}
	filterTypes := func(in []core.Title) []core.Title {
		if len(allowed) == 0 {
			return in
		}
		out := make([]core.Title, 0, len(in))
		for _, t := range in {
			if allowed[t.Type] {
				out = append(out, t)
			}
		}
		return out
	}

	switch result.State {
	case "ready":
		if len(result.Items) == 0 {
			return nil, nil, false, nil
		}
		collection, items, handled, err := s.Vibe.Find(baseCtx, viewer, query)
		if err != nil {
			return nil, nil, false, nil
		}
		if handled {
			items = filterTypes(items)
			if !wantCollection || (len(allowed) > 0 && collection != nil && !allowed[collection.Type] && len(items) == 0) {
				collection = nil
			} else if collection != nil && len(items) > 0 && !allowed[collection.Type] {
				collection.Type = items[0].Type
			}
			if len(items) == 0 && collection == nil {
				return nil, nil, false, nil
			}
			return collection, items, true, nil
		}
		items = filterTypes(s.Vibe.filterItems(baseCtx, viewer, result.Items))
		if len(items) == 0 {
			return nil, nil, false, nil
		}
		return nil, items, true, nil
	case "partial":
		if len(result.Items) == 0 {
			return nil, nil, false, nil
		}
		items := filterTypes(s.Vibe.filterItems(baseCtx, viewer, result.Items))
		if len(items) == 0 {
			return nil, nil, false, nil
		}
		return nil, items, true, nil
	default:
		return nil, nil, false, nil
	}
}

func mergeAIAndKeyword(ai, keyword []core.Title) []core.Title {
	out, _ := frontend.MergeSearchTitleIdentities(ai, keyword)
	return out
}

func (s Search) filterCandidates(ctx context.Context, viewer *core.User, items []core.Title, allowed map[core.MediaType]bool, filterTypes bool) []core.Title {
	if filterTypes {
		items = slices.DeleteFunc(slices.Clone(items), func(t core.Title) bool { return !allowed[t.Type] })
	}
	_, filtered := s.Visibility.AdmitTitles(ctx, viewer, items)
	return filtered
}

type SearchResults = frontend.SearchResults
type FamiliarSource = frontend.FamiliarSource
