package experience

import (
	"context"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	watchstate "github.com/braedonsaunders/ether/internal/state"
)

// Continue coordinates resume and next-episode selection using viewer-scoped dependencies.
type Continue struct {
	IndexedHome         func(context.Context) bool
	ownedEpisodeSources func(context.Context, *core.Viewer, []core.RatingKey) (map[string][]core.RatingKey, error)
	continueAnchorShows func(context.Context, []core.RatingKey) (map[core.RatingKey]core.RatingKey, error)
	// ShowOnDeck provides the surface-specific selector for history-eligible shows.
	ShowOnDeck func(context.Context, core.RatingKey) (*core.Title, map[core.RatingKey]core.WatchStatus)
	// WithOnDeckContext gives both title prefetch and episode selection the
	// same bounded history window for request-local reads.
	WithOnDeckContext func(context.Context, []core.RatingKey) context.Context
	// PrepareShowOnDeck batches the history candidates before selection. It
	// runs after prefetching the parent titles.
	PrepareShowOnDeck func(context.Context, []core.RatingKey) context.Context
	// PrefetchTitles, when set, loads titles Visible will look up (the
	// walk's shows) in one batch for the rest of the request.
	PrefetchTitles func(context.Context, []core.RatingKey)

	Filter func(context.Context, *core.User, []core.Title) []core.Title
	// libraryScoped marks the library-scoped shelf (WithoutFilter): it shows
	// every resume, including titles removed from the personal row.
	libraryScoped bool
	State         core.State
	EpisodeOrder  interface {
		Grouped(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	}
	Now           func() time.Time
	Grandchildren func(context.Context, core.RatingKey) ([]core.Title, error)
	NextEpisode   func(context.Context, core.RatingKey) (*core.Title, error)
	// NextEpisodes, when set, is NextEpisode for several episodes at once
	// (absent keys have none); it must agree with NextEpisode.
	NextEpisodes        func(context.Context, []core.RatingKey) (map[core.RatingKey]*core.Title, error)
	Visible             func(context.Context, *core.User, *core.Title) bool
	PrepareVisibility   func(context.Context, *core.User, []core.Title) context.Context
	Listed              func(context.Context, []core.Title) []core.Title
	PreloadRatings      func(context.Context, *core.User, []core.Title) context.Context
	SameDayUnavailable  func(context.Context, *core.Title) bool
	PrepareAvailability func(context.Context, []core.Title) func(*core.Title) bool
	GetTitles           func(context.Context, []core.RatingKey) []core.Title
	SectionAllowed      func(*core.User, core.MediaType) bool
	OnError             func(error)
	// FavoriteShowsFor reports which candidate series are the viewer's
	// favourites. It is asked only about the series of this response's
	// candidates, so it never reads the whole favourites list.
	FavoriteShowsFor func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	// Unrestricted is a trusted policy capability; nil fails closed. It is
	// supplied only when the catalogue and policy authorize the legacy path.
	Unrestricted func(*core.User) bool
}

func seriesOfTitle(t core.Title) core.RatingKey {
	if t.Type == core.TypeShow {
		return t.Key
	}
	if t.ShowKey != 0 {
		return t.ShowKey
	}
	if t.Type == core.TypeSeason {
		return t.Key.Parent()
	}
	return t.EpisodeShowKey()
}

const (
	continueSuccessorLimit = 32
	continueHistoryLimit   = 200
)

func (c Continue) nextHistory(ctx context.Context, viewer *core.User) []core.HistoryEntry {
	// Prefer one completed anchor per series, so a binge or movie history
	// cannot crowd older unfinished shows out of the bounded candidate list.
	var history []core.HistoryEntry
	var err error
	if source, ok := c.State.(interface {
		ContinueEpisodeAnchors(context.Context, int64, int) ([]core.HistoryEntry, error)
	}); ok {
		history, err = source.ContinueEpisodeAnchors(ctx, viewer.ID, continueHistoryLimit)
	} else {
		history, err = c.State.History(ctx, viewer.ID, time.Time{}, continueHistoryLimit)
	}
	if err != nil {
		responseexpiry.Note(ctx, c.Now())
		if c.OnError != nil {
			c.OnError(err)
		}
		return nil
	}
	return history
}

func (c Continue) appendNext(ctx context.Context, viewer *core.User, titles []core.Title, state map[core.RatingKey]core.WatchStatus) []core.Title {
	ctx = core.WithCatalogViewer(ctx, viewer)
	return c.advanceHistory(ctx, viewer, titles, state, c.nextHistory(ctx, viewer))
}

func (c Continue) advanceHistory(ctx context.Context, viewer *core.User, titles []core.Title, state map[core.RatingKey]core.WatchStatus, history []core.HistoryEntry) []core.Title {
	seen := map[core.RatingKey]bool{}
	for _, t := range titles {
		if t.Type == core.TypeEpisode {
			seen[t.EpisodeShowKey()] = true
		}
	}
	showByEpisode := make(map[core.RatingKey]core.RatingKey, len(history))
	var unknown []core.RatingKey
	for _, h := range history {
		if !h.Completed || h.Key.Kind() != core.KindEpisode {
			continue
		}
		if h.Snapshot != nil && h.Snapshot.ShowKey != 0 {
			showByEpisode[h.Key] = h.Snapshot.ShowKey
		} else if show := h.Key.Parent().Parent(); show != 0 {
			showByEpisode[h.Key] = show
		} else {
			unknown = append(unknown, h.Key)
		}
	}
	if c.GetTitles != nil && len(unknown) > 0 {
		for _, title := range c.GetTitles(ctx, unknown) {
			showByEpisode[title.Key] = seriesOfTitle(title)
		}
	}
	// Other State implementations still expose history. Check watch state
	// before collapsing their history so an undone completion can fall back.
	// All successors come from the same bounded history window.
	window := continueHistoryLimit
	for offset := 0; offset < len(history) && ctx.Err() == nil; offset += window {
		batch := history[offset:min(offset+window, len(history))]
		var keys []core.RatingKey
		for _, h := range batch {
			if h.Completed && showByEpisode[h.Key] != 0 && !seen[showByEpisode[h.Key]] {
				keys = append(keys, h.Key)
			}
		}
		if len(keys) == 0 {
			continue
		}
		statuses, err := c.State.GetMany(ctx, viewer.ID, keys)
		if err != nil {
			responseexpiry.Note(ctx, c.Now())
			if c.OnError != nil {
				c.OnError(err)
			}
			return titles
		}
		var recent []core.HistoryEntry
		var shows []core.RatingKey
		for _, h := range batch {
			show := showByEpisode[h.Key]
			if !h.Completed || show == 0 || seen[show] || statuses[h.Key].ViewCount == 0 {
				continue
			}
			seen[show] = true
			recent = append(recent, h)
			shows = append(shows, show)
		}
		titles = c.advanceSeries(ctx, viewer, titles, state, recent, shows, showByEpisode)
	}
	return titles
}

func (c Continue) advanceSeries(ctx context.Context, viewer *core.User, titles []core.Title, state map[core.RatingKey]core.WatchStatus,
	recent []core.HistoryEntry, shows []core.RatingKey, showByEpisode map[core.RatingKey]core.RatingKey) []core.Title {
	if len(recent) == 0 {
		return titles
	}
	indexed := c.NextEpisodes != nil && c.IndexedHome != nil && c.IndexedHome(ctx)
	onDeck := c.ShowOnDeck != nil && !indexed
	if onDeck && c.WithOnDeckContext != nil {
		ctx = c.WithOnDeckContext(ctx, shows)
	}
	if c.PrefetchTitles != nil && len(shows) > 0 {
		c.PrefetchTitles(ctx, shows)
	}
	if onDeck {
		deckCtx := ctx
		if c.PrepareShowOnDeck != nil {
			deckCtx = c.PrepareShowOnDeck(ctx, shows)
		}
		type deckCandidate struct {
			episode core.Title
			state   map[core.RatingKey]core.WatchStatus
			viewed  time.Time
		}
		var deck []deckCandidate
		var episodes []core.Title
		for _, h := range recent {
			if ep, states := c.ShowOnDeck(deckCtx, showByEpisode[h.Key]); ep != nil {
				deck = append(deck, deckCandidate{*ep, states, h.ViewedAt})
				episodes = append(episodes, *ep)
			}
		}
		if c.PreloadRatings != nil {
			ctx = c.PreloadRatings(ctx, viewer, episodes)
		}
		if c.PrepareVisibility != nil {
			ctx = c.PrepareVisibility(ctx, viewer, episodes)
		}
		unavailable := func(t *core.Title) bool { return c.SameDayUnavailable(ctx, t) }
		if c.PrepareAvailability != nil {
			unavailable = c.PrepareAvailability(ctx, episodes)
		}
		for _, item := range deck {
			ep, states := &item.episode, item.state
			if !c.Visible(ctx, viewer, ep) || unavailable(ep) {
				continue
			}
			st := states[ep.Key]
			if st.ContinueFinished() && !st.CurrentResume() {
				continue
			}
			for _, parentState := range states {
				if parentState.UpdatedAt.After(st.UpdatedAt) {
					st.UpdatedAt = parentState.UpdatedAt
				}
			}
			if st.LastViewedAt.Before(item.viewed) {
				st.LastViewedAt = item.viewed
			}
			state[ep.Key] = st
			titles = append(titles, *ep)
		}
		return titles
	}
	home := indexed || (frontend.FullHomeBuild(ctx) || frontend.HasHomeResponseBudget(ctx)) && c.NextEpisodes != nil
	if indexed && c.ownedEpisodeSources != nil {
		scope, _ := core.LibraryVisibilityScope(ctx)
		ownedSection := len(scope.CatalogueSources) == 1 &&
			(core.IsLocalCatalogueSource(scope.CatalogueSources[0]) || core.IsArrCatalogueSource(scope.CatalogueSources[0]))
		if !ownedSection {
			sources, err := c.ownedEpisodeSources(ctx, viewer, shows)
			if err != nil {
				responseexpiry.Note(ctx, c.Now())
				if c.OnError != nil {
					c.OnError(err)
				}
				return titles
			}
			ctx = core.WithHomeOwnedEpisodeSources(ctx, sources)
		}
	}
	var homeOrder frontend.HomeEpisodeOrder
	if home {
		homeOrder, _ = c.EpisodeOrder.(frontend.HomeEpisodeOrder)
		if homeOrder != nil {
			ctx = reqmemo.WithPageSnapshot(ctx)
		}
	}
	grouped := map[core.RatingKey]bool{}
	if c.EpisodeOrder != nil {
		var err error
		if homeOrder != nil {
			grouped, err = homeOrder.HomeGrouped(ctx, viewer, shows)
		} else {
			grouped, err = c.EpisodeOrder.Grouped(ctx, viewer, shows)
		}
		if err != nil {
			responseexpiry.Note(ctx, c.Now())
			return titles
		}
	}
	if home {
		return c.appendNextHome(ctx, viewer, titles, state, recent, showByEpisode, grouped, homeOrder)
	}
	// Each show's first next episode and its watch state are read up front
	// in one batch; the walk below reads further only past a watched one.
	firstNext := map[core.RatingKey]*core.Title{}
	firstNextRead := false
	var walk []core.RatingKey
	for _, h := range recent {
		if ctx.Err() == nil && !grouped[showByEpisode[h.Key]] {
			walk = append(walk, h.Key)
		}
	}
	if c.NextEpisodes != nil && len(walk) > 0 {
		if got, err := c.NextEpisodes(ctx, walk); err == nil {
			firstNext = got
			firstNextRead = true
		}
	} else {
		for _, k := range walk {
			if next, err := c.NextEpisode(ctx, k); err == nil && next != nil {
				firstNext[k] = next
			}
		}
	}
	var nextKeys []core.RatingKey
	for _, k := range walk {
		if next := firstNext[k]; next != nil {
			nextKeys = append(nextKeys, next.Key)
		}
	}
	nextStates := map[core.RatingKey]core.WatchStatus{}
	nextStatesRead := false
	if len(nextKeys) > 0 {
		if got, err := c.State.GetMany(ctx, viewer.ID, nextKeys); err == nil {
			nextStates = got
			nextStatesRead = true
		}
	}
	firstCtx := ctx
	firstTitles := make([]core.Title, 0, len(firstNext))
	for _, key := range walk {
		if title := firstNext[key]; title != nil {
			firstTitles = append(firstTitles, *title)
		}
	}
	if c.PrepareVisibility != nil && viewer != nil && !viewer.IsOwner {
		firstCtx = c.PrepareVisibility(ctx, viewer, firstTitles)
	}
	var firstListed map[core.RatingKey]bool
	if c.Listed != nil {
		firstListed = make(map[core.RatingKey]bool, len(firstTitles))
		for _, title := range c.Listed(ctx, firstTitles) {
			firstListed[title.Key] = true
		}
	}
	var firstUnavailable func(*core.Title) bool
	if c.PrepareAvailability != nil {
		firstUnavailable = c.PrepareAvailability(ctx, firstTitles)
	}
	for _, h := range recent {
		if ctx.Err() != nil {
			break
		}
		current := h.Key
		show := showByEpisode[h.Key]
		var ordered []core.Title
		if grouped[show] {
			eps, e := c.Grandchildren(ctx, show)
			if e != nil {
				continue
			}
			for i := range eps {
				if eps[i].Key == current {
					ordered = eps[i+1:]
					break
				}
			}
		}
		orderedCtx := ctx
		if c.PrepareVisibility != nil && viewer != nil && !viewer.IsOwner && len(ordered) > 0 {
			orderedCtx = c.PrepareVisibility(ctx, viewer, ordered[:min(continueSuccessorLimit, len(ordered))])
		}
		for n := 0; n < continueSuccessorLimit; n++ {
			var next *core.Title
			var nextErr error
			visibleCtx := ctx
			if grouped[show] {
				if n >= len(ordered) {
					break
				}
				next = &ordered[n]
				visibleCtx = orderedCtx
			} else {
				if n == 0 && (firstNextRead || firstNext[current] != nil) {
					next = firstNext[current]
					visibleCtx = firstCtx
				} else {
					next, nextErr = c.NextEpisode(ctx, current)
				}
				if nextErr != nil || next == nil || next.Key == current {
					break
				}
			}
			current = next.Key
			if next.Season == 0 {
				continue
			}
			batched := n == 0 && !grouped[show] && firstNext[h.Key] != nil
			if c.Listed != nil && (batched && !firstListed[next.Key] ||
				!batched && len(c.Listed(ctx, []core.Title{*next})) == 0) {
				continue
			}
			if !next.Released.IsZero() && next.Released.After(c.Now()) {
				break
			}
			if !c.Visible(visibleCtx, viewer, next) {
				break
			}
			unavailable := firstUnavailable
			if !batched || unavailable == nil {
				unavailable = func(title *core.Title) bool { return c.SameDayUnavailable(ctx, title) }
			}
			if unavailable(next) {
				break
			}
			st, ok := nextStates[next.Key]
			if (!ok && (!nextStatesRead || grouped[show])) || n > 0 {
				var e error
				if st, e = c.State.Get(ctx, viewer.ID, next.Key); e != nil {
					break
				}
			}
			if watchstate.ContinueFinished(st) && !st.CurrentResume() {
				continue
			}
			st.Key = next.Key
			if st.LastViewedAt.Before(h.ViewedAt) {
				st.LastViewedAt = h.ViewedAt
			}
			state[next.Key] = st
			titles = append(titles, *next)
			break
		}
	}
	return titles
}

// appendNextHome walks one successor per unfinished show at each step, so a
// watched episode or a title outside the library does not start point reads.
func (c Continue) appendNextHome(ctx context.Context, viewer *core.User, titles []core.Title, state map[core.RatingKey]core.WatchStatus, recent []core.HistoryEntry, showByEpisode map[core.RatingKey]core.RatingKey, grouped map[core.RatingKey]bool, homeOrder frontend.HomeEpisodeOrder) []core.Title {
	type walk struct {
		key     core.RatingKey
		ordered []core.Title
		grouped bool
		result  *core.Title
	}
	saved, hasSeek := c.EpisodeOrder.(interface {
		HomeSuccessors(context.Context, *core.User, map[core.RatingKey]core.RatingKey) (map[core.RatingKey]*core.Title, error)
	})
	var groups map[core.RatingKey]frontend.HomeEpisodeGroup
	if !hasSeek && homeOrder != nil && len(grouped) > 0 {
		shows := make([]core.RatingKey, 0, len(grouped))
		for show := range grouped {
			shows = append(shows, show)
		}
		var err error
		groups, err = homeOrder.HomeGroups(ctx, viewer, shows)
		if err != nil {
			responseexpiry.Note(ctx, c.Now())
			if c.OnError != nil {
				c.OnError(err)
			}
			return titles
		}
	}
	walks := make([]walk, len(recent))
	for i, h := range recent {
		show := showByEpisode[h.Key]
		walks[i].key, walks[i].grouped = h.Key, grouped[show]
		if !grouped[show] || hasSeek {
			continue
		}
		ordered := groups[show].Episodes
		if homeOrder == nil {
			var err error
			ordered, err = c.Grandchildren(ctx, show)
			if err != nil {
				continue
			}
		}
		for j := range ordered {
			if ordered[j].Key == h.Key {
				walks[i].ordered = ordered[j+1:]
				break
			}
		}
	}
	now := c.Now()
	for step := 0; step < continueSuccessorLimit && ctx.Err() == nil; step++ {
		var anchors []core.RatingKey
		savedAnchors := make(map[core.RatingKey]core.RatingKey)
		active := false
		for i, w := range walks {
			active = active || w.key != 0
			if !w.grouped && w.key != 0 {
				anchors = append(anchors, w.key)
			} else if hasSeek && w.key != 0 {
				savedAnchors[w.key] = showByEpisode[recent[i].Key]
			}
		}
		if !active {
			break
		}
		var next, savedNext map[core.RatingKey]*core.Title
		var err error
		if len(anchors) != 0 {
			next, err = c.NextEpisodes(ctx, anchors)
		}
		if err == nil && len(savedAnchors) != 0 {
			savedNext, err = saved.HomeSuccessors(ctx, viewer, savedAnchors)
		}
		if err != nil {
			responseexpiry.Note(ctx, c.Now())
			if c.OnError != nil {
				c.OnError(err)
			}
			break
		}
		var candidates []core.Title
		var keys []core.RatingKey
		byWalk := make([]*core.Title, len(walks))
		for i := range walks {
			w := &walks[i]
			if w.key == 0 {
				continue
			}
			candidate := next[w.key]
			if w.grouped {
				if hasSeek {
					candidate = savedNext[w.key]
				} else if step < len(w.ordered) {
					candidate = &w.ordered[step]
				}
			}
			if candidate == nil || candidate.Key == w.key {
				w.key = 0
				continue
			}
			w.key = candidate.Key
			if candidate.Season > 0 && candidate.Episode > 0 {
				byWalk[i] = candidate
				candidates = append(candidates, *candidate)
				keys = append(keys, candidate.Key)
			}
		}
		if len(candidates) == 0 {
			continue
		}
		listed := make(map[core.RatingKey]bool, len(candidates))
		if c.Listed != nil {
			for _, candidate := range c.Listed(ctx, candidates) {
				listed[candidate.Key] = true
			}
		}
		visibleCtx := ctx
		if c.PreloadRatings != nil {
			visibleCtx = c.PreloadRatings(visibleCtx, viewer, candidates)
		}
		if c.PrepareVisibility != nil {
			visibleCtx = c.PrepareVisibility(visibleCtx, viewer, candidates)
		}
		unavailable := func(t *core.Title) bool { return c.SameDayUnavailable(ctx, t) }
		if c.PrepareAvailability != nil {
			unavailable = c.PrepareAvailability(ctx, candidates)
		}
		statuses, err := c.State.GetMany(ctx, viewer.ID, keys)
		if err != nil {
			responseexpiry.Note(ctx, c.Now())
			if c.OnError != nil {
				c.OnError(err)
			}
			break
		}
		for i, candidate := range byWalk {
			if candidate == nil || c.Listed != nil && !listed[candidate.Key] {
				continue
			}
			if candidate.Released.After(now) || !c.Visible(visibleCtx, viewer, candidate) {
				walks[i].key = 0
				continue
			}
			status := statuses[candidate.Key]
			if unavailable(candidate) {
				if status.CurrentResume() {
					walks[i].key = 0
				}
				continue
			}
			if watchstate.ContinueFinished(status) && !status.CurrentResume() {
				continue
			}
			walks[i].key, walks[i].result = 0, candidate
			status.Key = candidate.Key
			if status.LastViewedAt.Before(recent[i].ViewedAt) {
				status.LastViewedAt = recent[i].ViewedAt
			}
			state[candidate.Key] = status
		}
	}
	for _, w := range walks {
		if w.result != nil {
			titles = append(titles, *w.result)
		}
	}
	return titles
}

func (c Continue) InProgress(ctx context.Context, viewer *core.User, kind core.MediaType, limit int) ([]core.Title, map[core.RatingKey]core.WatchStatus) {
	items, state, _ := c.read(ctx, viewer, kind, limit, false, false)
	return items, state
}

// Candidates returns the ordered, bounded TV continuation selection before
// consumers apply their own resume/next and library filters.
func (c Continue) Candidates(ctx context.Context, viewer *core.User) []ContinueCandidate {
	items, _, _ := c.readCandidates(ctx, viewer, core.TypeShow, 0, true, false, nil)
	return items
}

func (c Continue) read(ctx context.Context, viewer *core.User, kind core.MediaType, limit int, filtered, overflow bool) ([]core.Title, map[core.RatingKey]core.WatchStatus, bool) {
	candidates, state, more := c.readCandidates(ctx, viewer, kind, limit, filtered, overflow, nil)
	return candidateTitles(candidates), state, more
}

func candidateTitles(candidates []ContinueCandidate) []core.Title {
	if len(candidates) == 0 {
		return nil
	}
	titles := make([]core.Title, len(candidates))
	for i, candidate := range candidates {
		titles[i] = candidate.Title
	}
	return titles
}

func (c Continue) readCandidates(ctx context.Context, viewer *core.User, kind core.MediaType, limit int, filtered, overflow bool, page *continuePage) ([]ContinueCandidate, map[core.RatingKey]core.WatchStatus, bool) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if c.State == nil || viewer == nil {
		return nil, nil, false
	}
	unrestricted := c.Unrestricted != nil && c.Unrestricted(viewer)
	wanted := limit
	if overflow {
		wanted++
	}
	request := max(wanted*2+10, 1)
	budget := max(request, 1000)
	if kind != core.TypeMovie {
		// The TV selection already considers the full viewer window. Seek
		// it once instead of rereading successively larger prefixes.
		request = budget
	}
	var resumes []core.Title
	var accepted []ContinueCandidate
	state := map[core.RatingKey]core.WatchStatus{}
	// Titles are checked in growing slices of the viewer's window, so a
	// page whose first titles are visible hydrates only those. The window
	// itself is read at most twice: the first slice, then (only when hidden
	// or finished titles leave the page short) the whole budget at once.
	var window []core.WatchStatus
	fetched := 0
	position := 0
	for {
		if request > fetched && len(window) >= fetched {
			fetch := request
			if fetched > 0 {
				fetch = budget
			}
			statuses, err := c.State.InProgress(ctx, viewer.ID, fetch)
			if err != nil {
				if c.OnError != nil {
					c.OnError(err)
				}
				break
			}
			window, fetched = statuses, fetch
		}
		statuses := window[:min(request, len(window))]
		if position > len(statuses) {
			break
		}
		resumes = append(resumes, c.resumeBatch(ctx, viewer, state, statuses[position:], unrestricted)...)
		position = len(statuses)

		// After the resume window is filled, older movie positions cannot
		// change its order. TV can promote a favorite series or replace a
		// successor with a resume, so it uses the same budget at any page size.
		if kind == core.TypeMovie {
			accepted = c.finishCandidates(ctx, viewer, kind, resumes, nil, state, unrestricted, filtered)
		}
		if (kind == core.TypeMovie && wanted > 0 && len(accepted) >= wanted) ||
			len(statuses) < request || request >= budget || ctx.Err() != nil ||
			(unrestricted && !filtered && kind == core.TypeMovie) {
			break
		}
		request = min(request*2, budget)
	}
	if kind != core.TypeMovie {
		if page != nil {
			accepted = c.selectContinuePage(ctx, viewer, resumes, state, unrestricted, *page)
		} else {
			combined := c.appendNext(ctx, viewer, resumes, state)
			accepted = c.finishCandidates(ctx, viewer, kind, resumes, combined[len(resumes):], state, unrestricted, filtered)
		}
	}
	more := overflow && len(accepted) > limit
	if (limit > 0 || overflow) && len(accepted) > limit {
		accepted = accepted[:limit]
	}
	if !unrestricted {
		visibleState := make(map[core.RatingKey]core.WatchStatus, len(accepted))
		for _, candidate := range accepted {
			visibleState[candidate.Title.Key] = state[candidate.Title.Key]
		}
		state = visibleState
	}
	return accepted, state, more
}

// ContinueCandidate identifies the winning title and its role in a show's
// continuation. Movies and other standalone titles have no show identity.
type ContinueCandidate struct {
	Title  core.Title
	Show   core.RatingKey
	Resume bool
}

func resumeEligible(status core.WatchStatus) bool {
	return status.ViewOffset == 0 || status.CurrentResume()
}

func continueCandidate(title core.Title, resume bool) ContinueCandidate {
	return ContinueCandidate{Title: title, Show: title.EpisodeShowKey(), Resume: resume}
}

func regularContinueTitle(title core.Title) bool {
	return title.Type != core.TypeEpisode || title.Season != 0
}

// takeContinueCandidate keeps the first eligible candidate per show in the
// caller's order. Callers apply their scope before taking candidates.
func takeContinueCandidate(seen map[core.RatingKey]bool, candidate ContinueCandidate) bool {
	if candidate.Show == 0 {
		return true
	}
	if seen[candidate.Show] {
		return false
	}
	seen[candidate.Show] = true
	return true
}

func (c Continue) resumeBatch(ctx context.Context, viewer *core.User, state map[core.RatingKey]core.WatchStatus, sts []core.WatchStatus, unrestricted bool) []core.Title {
	ctx = core.WithCatalogViewer(ctx, viewer)
	keys := make([]core.RatingKey, 0, len(sts))
	for _, st := range sts {
		if !resumeEligible(st) {
			continue
		}
		keys = append(keys, st.Key)
		state[st.Key] = st
	}
	candidates := c.GetTitles(ctx, keys)
	if !unrestricted && c.PreloadRatings != nil {
		ctx = c.PreloadRatings(ctx, viewer, candidates)
	}
	if !unrestricted && c.PrepareVisibility != nil {
		ctx = c.PrepareVisibility(ctx, viewer, candidates)
	}
	// Visibility checks the episode's parent. Preload all parents once, just
	// as appendNext does for completed episodes, before checking candidates.
	if c.PrefetchTitles != nil {
		seen := map[core.RatingKey]bool{}
		var shows []core.RatingKey
		for _, title := range candidates {
			if title.ShowKey != 0 && !seen[title.ShowKey] {
				seen[title.ShowKey] = true
				shows = append(shows, title.ShowKey)
			}
		}
		if len(shows) > 0 {
			c.PrefetchTitles(ctx, shows)
		}
	}
	titles := make([]core.Title, 0, len(candidates))
	for i := range candidates {
		if !regularContinueTitle(candidates[i]) {
			continue
		}
		if _, ok := state[candidates[i].Key]; !ok {
			continue
		}
		allowed := unrestricted || c.Visible(ctx, viewer, &candidates[i])
		if allowed && (c.SectionAllowed == nil || c.SectionAllowed(viewer, candidates[i].Type)) {
			titles = append(titles, candidates[i])
		}
	}
	return titles
}

func (c Continue) finishCandidates(ctx context.Context, viewer *core.User, t core.MediaType, resumes, successors []core.Title,
	state map[core.RatingKey]core.WatchStatus, unrestricted, filtered bool) []ContinueCandidate {
	titles := make([]core.Title, 0, len(resumes)+len(successors))
	titles = append(titles, resumes...)
	titles = append(titles, successors...)
	resumeKeys := make(map[core.RatingKey]bool, len(resumes))
	for _, title := range resumes {
		resumeKeys[title.Key] = true
	}
	for _, title := range successors {
		if state[title.Key].CurrentResume() {
			resumeKeys[title.Key] = true
		}
	}
	sort.SliceStable(titles, func(i, j int) bool {
		a, b := state[titles[i].Key], state[titles[j].Key]
		a.Key, b.Key = titles[i].Key, titles[j].Key
		if titles[i].Type == core.TypeEpisode && titles[j].Type == core.TypeEpisode &&
			a.CurrentResume() && b.CurrentResume() {
			return a.MoreRecentResume(b)
		}
		if !a.LastViewedAt.Equal(b.LastViewedAt) {
			return a.LastViewedAt.After(b.LastViewedAt)
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		return titles[i].Key < titles[j].Key
	})
	if t != core.TypeMovie && c.FavoriteShowsFor != nil {
		seen := map[core.RatingKey]bool{}
		var keys []core.RatingKey
		for _, title := range titles {
			if title.Type != core.TypeEpisode {
				continue
			}
			key := seriesOfTitle(title)
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
		if favorites, err := c.FavoriteShowsFor(ctx, viewer, keys); err == nil {
			PrioritizeFavoriteShows(titles, favorites)
		}
	}
	if !unrestricted && c.PreloadRatings != nil {
		ctx = c.PreloadRatings(ctx, viewer, titles)
	}
	if !unrestricted && c.PrepareVisibility != nil {
		ctx = c.PrepareVisibility(ctx, viewer, titles)
	}
	out := titles[:0]
	for _, ti := range titles {
		if t != "" {
			want := t
			if t == core.TypeShow {
				want = core.TypeEpisode
			}
			if ti.Type != want {
				continue
			}
		}
		allowed := unrestricted || c.Visible(ctx, viewer, &ti)
		if !allowed || !regularContinueTitle(ti) || (c.SectionAllowed != nil && !c.SectionAllowed(viewer, ti.Type)) {
			continue
		}
		out = append(out, ti)
	}
	if filtered {
		if c.Filter != nil {
			out = c.Filter(ctx, viewer, out)
		} else if !c.libraryScoped {
			out, _ = c.filterHidden(ctx, viewer, out)
		}
	}
	seenShows := map[core.RatingKey]bool{}
	var selected []ContinueCandidate
	for _, title := range out {
		candidate := continueCandidate(title, resumeKeys[title.Key])
		if takeContinueCandidate(seenShows, candidate) {
			selected = append(selected, candidate)
		}
	}
	return selected
}

// PrioritizeFavoriteShows stably promotes episodes of favorite shows without changing order within groups.
func PrioritizeFavoriteShows(titles []core.Title, favorites map[core.RatingKey]bool) {
	if len(favorites) == 0 {
		return
	}
	sort.SliceStable(titles, func(i, j int) bool {
		favorite := func(t core.Title) bool {
			if t.Type != core.TypeEpisode {
				return false
			}
			return favorites[seriesOfTitle(t)]
		}
		return favorite(titles[i]) && !favorite(titles[j])
	})
}

// Row applies the viewer's Continue Watching preferences after resume selection.
func (c Continue) Row(ctx context.Context, viewer *core.User, kind core.MediaType, limit int) ([]core.Title, map[core.RatingKey]core.WatchStatus) {
	items, state, _ := c.read(ctx, viewer, kind, limit, true, false)
	return items, state
}

// Shelf reports overflow after applying the viewer's Continue Watching preferences.
func (c Continue) Shelf(ctx context.Context, viewer *core.User, kind core.MediaType, limit int) ([]core.Title, map[core.RatingKey]core.WatchStatus, bool) {
	return c.read(ctx, viewer, kind, max(limit, 0), true, true)
}

// WithoutFilter returns a copy with the personal filter disabled (the
// library-scoped shelf path). Titles removed from the personal row stay on
// this shelf.
func (c Continue) WithoutFilter() frontend.Continue {
	c.Filter = nil
	c.libraryScoped = true
	return c
}
