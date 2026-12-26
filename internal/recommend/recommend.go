// Package recommend supplies detail-page related rows. Home and section
// composition, taste models and caches live in internal/personalize.
package recommend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/state"
)

// TraktSource is the optional Trakt dependency (internal/trakt.Client).
// Implementations return (nil, nil) for users who have not connected.
type TraktSource interface {
	Recommendations(ctx context.Context, userID int64, limit int) ([]core.Title, error)
	Watchlist(ctx context.Context, userID int64, limit int) ([]core.Title, error)
}

// TraktHistorySource is optionally implemented by the TraktSource
// (internal/trakt.Client does): plays recorded on Trakt from other apps are
// merged into the local history model as completions.
type TraktHistorySource interface {
	PullHistory(ctx context.Context, userID int64, limit int) ([]core.HistoryEntry, error)
}

// LLMSource is the optional LLM dependency (internal/llm.Service).
// Client reads use only the optional CachedMoreLikeThis capability.
// Blocking generation remains available to background and owner callers.
type LLMSource interface {
	ThemedRows(ctx context.Context, user *core.User, seeds []core.Title, limit int) ([]core.Hub, error)
	MoreLikeThis(ctx context.Context, title *core.Title, limit int) ([]core.Title, error)
}

// EventSource invalidates the model cache on watch-state changes
// (internal/state.State).
type EventSource interface {
	Subscribe(func(state.Event)) func()
}

// Options supplies only the dependencies used by related recommendations.
type Options struct {
	Catalog core.Catalog
	State   core.State
	LLM     LLMSource
	Logger  *slog.Logger
	Scorer  core.PersonalScorer
}
type Recommender struct {
	catalog         core.Catalog
	state           core.State
	llm             LLMSource
	log             *slog.Logger
	scorerMu        sync.RWMutex
	scorer          core.PersonalScorer
	home            core.Recommender
	relatedWarnings sync.Map
}

var _ core.Recommender = (*Recommender)(nil)

func New(o Options) *Recommender {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Recommender{catalog: o.Catalog, state: o.State, llm: o.LLM, log: o.Logger, scorer: o.Scorer}
}

// SetHomeSource preserves the core.Recommender contract using the one production
// Home engine. It does not maintain another model, cache, or event subscription.
func (r *Recommender) SetHomeSource(home core.Recommender) {
	r.scorerMu.Lock()
	r.home = home
	r.scorerMu.Unlock()
}
func (r *Recommender) HomeHubs(ctx context.Context, u *core.User, limit int) ([]core.Hub, error) {
	r.scorerMu.RLock()
	home := r.home
	r.scorerMu.RUnlock()
	if home == nil {
		return nil, fmt.Errorf("recommend: Home source not configured")
	}
	return home.HomeHubs(ctx, u, limit)
}
func (r *Recommender) SectionHubs(ctx context.Context, u *core.User, typ core.MediaType, limit int) ([]core.Hub, error) {
	r.scorerMu.RLock()
	home := r.home
	r.scorerMu.RUnlock()
	if home == nil {
		return nil, fmt.Errorf("recommend: Home source not configured")
	}
	return home.SectionHubs(ctx, u, typ, limit)
}

// Close is retained for callers which previously managed a model subscription.
func (r *Recommender) Close() {}

func (r *Recommender) SetScorer(s core.PersonalScorer) {
	r.scorerMu.Lock()
	r.scorer = s
	r.scorerMu.Unlock()
}

func (r *Recommender) personalOrder(ctx context.Context, user *core.User, items []core.Title) []core.Title {
	r.scorerMu.RLock()
	sc := r.scorer
	r.scorerMu.RUnlock()
	if sc == nil || user == nil || len(items) < 2 {
		return items
	}
	scores, err := sc.ScoreTitles(ctx, user, items)
	if err != nil || len(scores) == 0 {
		return items
	}
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, t := range items {
		v := scores[t.Key]
		lo, hi = math.Min(lo, v), math.Max(hi, v)
	}
	span := hi - lo
	if span <= 0 {
		return items
	}
	type ranked struct {
		t core.Title
		v float64
		i int
	}
	rs := make([]ranked, len(items))
	n := float64(len(items))
	for i, t := range items {
		rs[i] = ranked{t, 0.6*(1-float64(i)/n) + 0.4*(scores[t.Key]-lo)/span, i}
	}
	sort.SliceStable(rs, func(a, b int) bool {
		if rs[a].v != rs[b].v {
			return rs[a].v > rs[b].v
		}
		return rs[a].i < rs[b].i
	})
	out := make([]core.Title, len(rs))
	for i, x := range rs {
		out[i] = x.t
	}
	return out
}

func userIDOf(u *core.User) int64 {
	if u == nil {
		return 0
	}
	return u.ID
}

func dedupeTitles(items []core.Title) []core.Title {
	seen := map[core.RatingKey]bool{}
	out := items[:0:0]
	for _, t := range items {
		if seen[t.Key] {
			continue
		}
		seen[t.Key] = true
		out = append(out, t)
	}
	return out
}

func makeHub(id, title, hubContext string, typ core.MediaType, items []core.Title, user *core.User, limit int, seen map[core.RatingKey]bool) (core.Hub, bool) {
	items = dedupeTitles(FilterTitles(append([]core.Title(nil), items...), user))
	if seen != nil {
		kept := items[:0:0]
		for _, t := range items {
			if !seen[t.Key] {
				kept = append(kept, t)
			}
		}
		items = kept
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	if len(items) == 0 {
		return core.Hub{}, false
	}
	if seen != nil {
		for _, t := range items {
			seen[t.Key] = true
		}
	}
	return core.Hub{ID: id, Title: title, Type: typ, Context: hubContext, Style: "shelf", Promoted: true, Items: items}, true
}

// Leave part of the shared enrichment allowance for the remaining shelves
// and their visibility checks.
func relatedShelfContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if core.DetailRowSnapshot(ctx) {
		return context.WithCancel(ctx)
	}
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithTimeout(ctx, time.Until(deadline)/2)
	}
	return context.WithCancel(ctx)
}

func (r *Recommender) warnRelated(ctx context.Context, source string, err error) {
	if err != nil {
		core.ReportIncompleteDetailRows(ctx)
	}
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	// Key by code path and error class, never the message, so the set stays
	// bounded however errors are worded.
	class := fmt.Sprintf("%T", err)
	if errors.Is(err, context.DeadlineExceeded) {
		class = "deadline"
	}
	if _, logged := r.relatedWarnings.LoadOrStore([2]string{source, class}, struct{}{}); !logged {
		r.log.WarnContext(ctx, "recommend: related "+source+" failed", "err", err)
	}
}

func (r *Recommender) browseFor(ctx context.Context, user *core.User, q core.BrowseQuery) ([]core.Title, error) {
	if user != nil && user.MaxContentRating != "" {
		q.Filter.MaxContentRating = user.MaxContentRating
	}
	page, err := r.catalog.Browse(ctx, q)
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

func unwatchedOnly(items []core.Title, statuses map[core.RatingKey]core.WatchStatus) []core.Title {
	if len(statuses) == 0 {
		return items
	}
	out := items[:0:0]
	for _, t := range items {
		ws := statuses[t.Key]
		if ws.ViewCount == 0 {
			out = append(out, t)
		}
	}
	return out
}

// RelatedTitle reads the stored detail facts used by related and post-play rows.
func RelatedTitle(ctx context.Context, catalog core.Catalog, key core.RatingKey) (*core.Title, error) {
	if cached, ok := catalog.(interface {
		CachedGet(context.Context, core.RatingKey) (*core.Title, error)
	}); ok {
		return cached.CachedGet(ctx, key)
	}
	return catalog.Get(ctx, key)
}

func (r *Recommender) Related(ctx context.Context, user *core.User, key core.RatingKey, limit int) ([]core.Hub, error) {
	ctx = core.WithLocalResponse(ctx)
	if r.catalog == nil {
		return nil, fmt.Errorf("recommend: no catalog configured")
	}
	if limit <= 0 {
		limit = 20
	}
	title, err := RelatedTitle(ctx, r.catalog, key)
	if err != nil {
		return nil, err
	}
	key = title.Key
	seen := map[core.RatingKey]bool{key: true}
	relType := title.Type // item type of the rows
	if relType == core.TypeSeason || relType == core.TypeEpisode {
		relType = core.TypeShow
	}
	var hubs []core.Hub
	add := func(id, hubTitle, hubContext string, items []core.Title, dedupeAcross bool) {
		var s map[core.RatingKey]bool
		if dedupeAcross {
			s = seen
		}
		if h, ok := makeHub(id, hubTitle, hubContext, relType, items, user, limit, s); ok {
			hubs = append(hubs, h)
		}
	}

	prefix := "movie"
	if title.Type == core.TypeShow || title.Type == core.TypeSeason || title.Type == core.TypeEpisode {
		prefix = "tv"
	}
	simKey := key
	if title.ShowKey != 0 && (title.Type == core.TypeSeason || title.Type == core.TypeEpisode) {
		simKey = title.ShowKey // seasons/episodes relate through their show
		seen[simKey] = true
	}
	var similar, recommendations, extra []core.Title
	matchCtx, cancelMatches := relatedShelfContext(ctx)
	if stored, ok := r.catalog.(interface {
		DetailMatches(context.Context, *core.User, core.RatingKey) ([]core.Title, []core.Title, error)
	}); ok {
		similar, recommendations, err = stored.DetailMatches(matchCtx, user, simKey)
	} else {
		similar, err = r.catalog.Similar(matchCtx, simKey, limit)
	}
	cancelMatches()
	r.warnRelated(ctx, "lists", err)
	// Read and admit TMDB memberships before optional AI and credit rows.
	var collection *core.Hub
	if title.CollectionID != 0 {
		load := func(ctx context.Context, id int64) (string, []core.Title, error) {
			return r.catalog.Collection(ctx, id)
		}
		if stored, ok := r.catalog.(interface {
			DetailCollection(context.Context, *core.User, int64) (string, []core.Title, error)
		}); ok {
			load = func(ctx context.Context, id int64) (string, []core.Title, error) {
				return stored.DetailCollection(ctx, user, id)
			}
		}
		collectionCtx, cancelCollection := relatedShelfContext(ctx)
		name, items, err := load(collectionCtx, title.CollectionID)
		cancelCollection()
		r.warnRelated(ctx, "collection", err)
		if err == nil && len(items) > 0 {
			if !slices.ContainsFunc(items, func(item core.Title) bool { return item.Key == key }) {
				items = append(slices.Clone(items), *title)
			}
			core.SortDetailCollection(items)
			if name == "" {
				name = title.CollectionName
			}
			if h, ok := makeHub(prefix+".collection", name, "hub."+prefix+".collection", title.Type, items, user, 0, nil); ok {
				h.Key = core.CollectionKey(title.CollectionID)
				h.More = len(h.Items) > limit
				h.Items = core.LimitDetailCollection(h.Items, key, limit)
				collection = &h
			}
		}
	}
	if cached, ok := r.llm.(interface {
		CachedMoreLikeThis(context.Context, *core.Title, int) ([]core.Title, error)
	}); ok {
		aiCtx, cancelAI := relatedShelfContext(ctx)
		extra, err = cached.CachedMoreLikeThis(aiCtx, title, limit)
		cancelAI()
		r.warnRelated(ctx, "AI matches", err)
		if err != nil {
			extra = nil
		}
	}
	addSource := func(suffix, label string, items []core.Title) {
		items = slices.DeleteFunc(slices.Clone(items), func(item core.Title) bool {
			return item.Key == key || item.Key == simKey
		})
		id := prefix + "." + suffix
		if h, ok := makeHub(id, label, "hub."+id, relType, items, user, limit, nil); ok {
			h.TitleMessage = rowtext.Label(label)
			hubs = append(hubs, h)
		}
	}
	label := "Similar Movies"
	if relType == core.TypeShow {
		label = "Similar Series"
	}
	addSource("similar", label, r.personalOrder(ctx, user, similar))
	addSource("recommendations", "Recommendations", r.personalOrder(ctx, user, recommendations))
	type personRow struct {
		person core.Person
		label  string
		items  []core.Title
	}
	var people []personRow
	personWork := func(p core.Person, roleWord string) {
		if p.TMDB == 0 {
			return
		}
		people = append(people, personRow{person: p, label: roleWord})
	}
	if len(title.Directors) > 0 {
		personWork(title.Directors[0], "from director")
	} else if len(title.Crew) > 0 {
		for _, cr := range title.Crew {
			if cr.Role == "Creator" || cr.Role == "Showrunner" {
				personWork(cr, "from creator")
				break
			}
		}
	}
	if len(title.Cast) > 0 {
		personWork(title.Cast[0], "with")
	}
	if len(title.Cast) > 1 {
		personWork(title.Cast[1], "with")
	}
	keys := make([]core.RatingKey, 0, len(extra))
	seenKeys := map[core.RatingKey]bool{}
	collect := func(items []core.Title) {
		for _, t := range items {
			if !seenKeys[t.Key] {
				keys = append(keys, t.Key)
				seenKeys[t.Key] = true
			}
		}
	}
	collect(extra)
	work := make(map[int64][]core.Title, len(people))
	var personIDs []int64
	for _, row := range people {
		id := row.person.TMDB
		if _, seen := work[id]; !seen {
			work[id] = nil
			personIDs = append(personIDs, id)
		}
	}
	creditsCtx, cancelCredits := relatedShelfContext(ctx)
	if source, ok := r.catalog.(interface {
		DetailPersonWorks(context.Context, []int64, string, int) (map[int64][]core.Title, error)
	}); ok {
		maxRating := ""
		if user != nil {
			maxRating = user.MaxContentRating
		}
		read, err := source.DetailPersonWorks(creditsCtx, personIDs, maxRating, limit)
		r.warnRelated(ctx, "credits", err)
		work = read
	} else {
		for _, id := range personIDs {
			items, err := r.browseFor(creditsCtx, user, core.BrowseQuery{Filter: core.Filter{Person: id}, Sort: core.SortPopularity, Desc: true, Limit: limit, NoTotal: true})
			r.warnRelated(ctx, "credits", err)
			work[id] = items
		}
	}
	cancelCredits()
	for _, id := range personIDs {
		collect(work[id])
	}
	for i := range people {
		people[i].items = work[people[i].person.TMDB]
	}
	var statuses map[core.RatingKey]core.WatchStatus
	if r.state != nil && len(keys) > 0 {
		stateCtx, cancelState := relatedShelfContext(ctx)
		batch, err := r.state.GetMany(stateCtx, userIDOf(user), keys)
		cancelState()
		r.warnRelated(ctx, "watch history", err)
		if err == nil {
			statuses = batch
		}
	}
	addSource("morelikethis", "More Like This", r.personalOrder(ctx, user, unwatchedOnly(extra, statuses)))

	if collection != nil {
		hubs = append(hubs, *collection)
	}
	for _, p := range people {
		items := r.personalOrder(ctx, user, unwatchedOnly(p.items, statuses))
		add(fmt.Sprintf("%s.by.actor.or.director.%d", prefix, p.person.TMDB), fmt.Sprintf("More %s %s", p.label, p.person.Name),
			"hub."+prefix+".by.actor.or.director", items, true)
	}
	return hubs, nil
}
