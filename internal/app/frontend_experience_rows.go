package app

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// Order the output after selection so row priority does not change which
// titles the existing cross-row deduplication keeps. Vela's collection shelf
// lists the rest of the franchise in release order, without the opened title.
func orderVelaDetailRows(rows []experience.RankedCandidate, current core.RatingKey) []experience.RankedCandidate {
	for i := range rows {
		if core.IsDetailCollectionRow(rows[i].ID) || rows[i].ID == "tv.collection" {
			rows[i].Items = velaFranchiseOrder(rows[i].Items, current)
			rows[i].Backfill = velaFranchiseOrder(rows[i].Backfill, current)
		}
	}
	rows = slices.DeleteFunc(rows, func(row experience.RankedCandidate) bool {
		return (core.IsDetailCollectionRow(row.ID) || row.ID == "tv.collection") && len(row.Items) == 0
	})
	rank := func(id string) int {
		switch id {
		case "tv.upnext":
			// The next episode leads an episode page, as DetailRows emits it.
			return -1
		case "movie.collection", "tv.collection":
			return 0
		case "movie.similar", "tv.similar":
			return 1
		case "movie.recommendations", "tv.recommendations":
			return 2
		case "movie.morelikethis", "tv.morelikethis":
			return 3
		case "movie.postplay", "tv.postplay":
			return 5
		default:
			return 4
		}
	}
	slices.SortStableFunc(rows, func(a, b experience.RankedCandidate) int {
		return rank(a.ID) - rank(b.ID)
	})
	return rows
}

// velaFranchiseOrder keeps the other entries oldest first, undated last.
func velaFranchiseOrder(items []core.Title, current core.RatingKey) []core.Title {
	out := slices.DeleteFunc(slices.Clone(items), func(t core.Title) bool { return t.Key == current })
	slices.SortStableFunc(out, func(a, b core.Title) int {
		switch {
		case a.Released.IsZero() != b.Released.IsZero():
			if a.Released.IsZero() {
				return 1
			}
			return -1
		case !a.Released.Equal(b.Released):
			return a.Released.Compare(b.Released)
		}
		return cmp.Compare(a.Key, b.Key)
	})
	return out
}

// appCandidateRanker translates the neutral situation into the existing
// personalization engine's request context without reassembling ranked rows.
type appCandidateRanker struct {
	app      *App
	fallback func(context.Context, *core.User, *core.Title) bool
}

func candidateHubContext(sit core.HomeSituation) core.HubContext {
	return core.HubContext{Daypart: sit.Daypart, Weekend: sit.Weekend, Now: sit.Now, SectionID: sit.LibraryID, Tab: sit.Tab, Product: sit.Product, Platform: sit.Platform, ClientID: sit.ClientID, SessionID: sit.SessionID}
}
func rankedCandidates(hubs []core.Hub, err error) ([]experience.RankedCandidate, error) {
	if err != nil {
		return nil, err
	}
	if hubs == nil {
		return nil, nil
	}
	out := make([]experience.RankedCandidate, len(hubs))
	for i, h := range hubs {
		out[i] = experience.RankedCandidate{ID: h.ID, CollectionEdited: h.CollectionEdited, PreviewOnFocus: h.PreviewOnFocus, RankedTop10: h.RankedTop10, Purpose: experience.CandidatePurpose(h), Title: h.Title, TitleMessage: h.TitleMessage, Type: h.Type, Style: h.Style, Promoted: h.Promoted, Items: h.Items, Backfill: h.Backfill, Collections: h.Collections, More: h.More, Key: h.Key, ItemCount: h.ItemCount, ItemBadges: h.ItemBadges}
	}
	return out, nil
}
func (r appCandidateRanker) Home(ctx context.Context, viewer *core.User, sit core.HomeSituation, limit int, allow func(context.Context, *core.User, *core.Title) bool) ([]experience.RankedCandidate, error) {
	if allow == nil {
		allow = r.fallback
	}
	if allow != nil {
		return rankedCandidates(r.app.personalize.HomeCandidatesWithPolicy(ctx, viewer, candidateHubContext(sit), limit, allow))
	}
	return rankedCandidates(r.app.personalize.HomeCandidatesFor(ctx, viewer, candidateHubContext(sit), limit))
}
func (r appCandidateRanker) Library(ctx context.Context, viewer *core.User, kind core.MediaType, sit core.HomeSituation, limit int, allow func(context.Context, *core.User, *core.Title) bool) ([]experience.RankedCandidate, error) {
	if allow == nil {
		allow = r.fallback
	}
	hc := candidateHubContext(sit)
	var hubs []core.Hub
	var err error
	if allow != nil {
		hubs, err = r.app.personalize.SectionCandidatesWithPolicy(ctx, viewer, kind, hc, limit, allow)
	} else {
		hubs, err = r.app.personalize.SectionCandidatesFor(ctx, viewer, kind, hc, limit)
	}
	if err != nil {
		return nil, err
	}
	utility := r.app.personalize.LibraryUtilityHubs(ctx, viewer, kind, hc, limit, allow)
	return rankedCandidates(append(utility, hubs...), nil)
}

type appResumeCandidates struct {
	app        *App
	libraries  []experience.Library
	visibility experience.Visibility
}

func (r appResumeCandidates) Continue(ctx context.Context, viewer *core.User, limit int) ([]core.Title, error) {
	return r.app.experienceContinue(ctx, viewer, r.libraries, r.visibility, limit)
}

// productionExperienceRows obtains real ranked candidate hubs from the shared
// personalization engine. Protocol adapters must not call the engine directly.
func (a *App) productionExperienceRows(ctx context.Context, req frontend.RowRequest, libraries []experience.Library, visibility experience.Visibility, stepAside *experience.StepAside) ([]experience.RankedCandidate, error) {
	if req.Viewer == nil || a.personalize == nil {
		return nil, core.ErrNotFound
	}
	// AdditionalRows supplies Ether's watchlist. The ranker can also
	// contribute the linked Trakt watchlist without assembling all Home rows.
	if req.Placement == frontend.PlacementHome && req.Purpose == frontend.RowWatchlist {
		if a.trakt == nil || !a.trakt.Connected(ctx, req.Viewer.ID) {
			return nil, nil
		}
		return rankedCandidates(a.personalize.WatchlistCandidates(ctx, req.Viewer, req.Limit))
	}
	// AdditionalRows supplies every live channel row.
	if req.Placement == frontend.PlacementHome && req.Purpose == frontend.RowLive {
		return nil, nil
	}
	// Next Up is viewer history even when a taste model is ready. Building
	// discovery candidates here visits dozens of unrelated catalogue windows.
	if req.Placement != frontend.PlacementDetail && req.Purpose == frontend.RowNextUp {
		limit := req.Limit
		if limit <= 0 {
			limit = 20
		}
		candidates, err := a.experienceContinueCandidates(ctx, req.Viewer, libraries, visibility)
		if err != nil {
			return nil, err
		}
		var items []core.Title
		for _, candidate := range candidates {
			if !candidate.Resume {
				items = append(items, candidate.Title)
				if len(items) == limit {
					break
				}
			}
		}
		return []experience.RankedCandidate{{ID: "home.ondeck", Purpose: frontend.RowNextUp, Items: items}}, nil
	}
	sit, ok := ctx.Value(experienceSituationKey{}).(core.HomeSituation)
	if !ok {
		return nil, core.ErrNotFound
	}
	hc := core.HubContext{Daypart: sit.Daypart, Weekend: sit.Weekend, Now: sit.Now, SectionID: sit.LibraryID, Tab: sit.Tab, Product: sit.Product, Platform: sit.Platform, ClientID: sit.ClientID, SessionID: sit.SessionID}
	switch req.Placement {
	case frontend.PlacementHome, frontend.PlacementLibrary:
		if req.Placement == frontend.PlacementLibrary && core.LiveApp(ctx) == "vela" {
			ctx = personalize.WithLibraryRowFactBatch(ctx)
		}
		ranker := appCandidateRanker{app: a}
		if stepAside != nil && stepAside.Active() {
			ctx, ranker.fallback = experience.CandidateVisibility(ctx, visibility)
		}
		composer := experience.CandidateComposer{Ranker: ranker, Resume: appResumeCandidates{a, libraries, visibility}, Libraries: libraries, Visibility: visibility, Restricted: a.safety.Restricted}
		return composer.Rows(ctx, req, sit)
	case frontend.PlacementDetail:
		if a.catalog == nil || req.Item == 0 {
			return nil, core.ErrNotFound
		}
		ctx = core.WithLocalResponse(ctx)
		title, err := a.cachedViewerTitle(ctx, req.Viewer, req.Item)
		if err != nil {
			return nil, err
		}
		if title == nil || !visibility.Visible(ctx, req.Viewer, title) {
			return nil, core.ErrNotFound
		}
		if req.Purpose == frontend.RowNextUp {
			return experience.DetailRows(ctx, req.Viewer, req.Item, 1, visibility, a.catalog.NextEpisode, nil, nil)
		}
		var postPlay func(context.Context, int) []core.PostPlayPick
		if a.cfg.Read().Personalize.PostPlay {
			postPlay = func(ctx context.Context, limit int) []core.PostPlayPick {
				picks, err := a.personalize.PostPlay(ctx, req.Viewer, req.Item, hc, limit)
				if err != nil {
					core.ReportIncompleteDetailRows(ctx)
					a.log.Debug("postplay picks", "key", req.Item, "err", err)
				}
				return picks
			}
		}
		next := a.catalog.NextEpisode
		if core.DetailRowSnapshot(ctx) {
			next = a.catalog.DetailNextEpisode
		}
		return experience.DetailRows(ctx, req.Viewer, req.Item, req.Limit, visibility, next, postPlay,
			func(ctx context.Context, limit int) ([]experience.RankedCandidate, error) {
				return rankedCandidates(a.personalize.Related(ctx, req.Viewer, req.Item, limit))
			})
	default:
		return nil, core.ErrNotFound
	}
}

// experienceContinue supplies the shared continue/next-up service with real app dependencies.
func (a *App) experienceContinue(ctx context.Context, viewer *core.User, libraries []experience.Library, surfaceVis experience.Visibility, limit int) ([]core.Title, error) {
	ctx = catalog.WithPageTitleSnapshots(ctx)
	var loadErr error
	c, partial, err := a.continueSelector(ctx, viewer, libraries, surfaceVis, func(err error) { loadErr = err })
	if err != nil {
		return nil, err
	}
	items, _ := c.Row(ctx, viewer, "", limit)
	if loadErr != nil {
		return items, loadErr
	}
	return a.catalog.CompleteContinueSuccessors(core.WithCatalogViewer(ctx, viewer), items, partial)
}

func (a *App) experienceContinueCandidates(ctx context.Context, viewer *core.User, libraries []experience.Library, surfaceVis experience.Visibility) ([]experience.ContinueCandidate, error) {
	ctx = catalog.WithPageTitleSnapshots(ctx)
	var loadErr error
	c, partial, err := a.continueSelector(ctx, viewer, libraries, surfaceVis, func(err error) { loadErr = err })
	if err != nil {
		return nil, err
	}
	items := c.Candidates(ctx, viewer)
	if loadErr != nil {
		return items, loadErr
	}
	titles := make([]core.Title, len(items))
	for i := range items {
		titles[i] = items[i].Title
	}
	titles, err = a.catalog.CompleteContinueSuccessors(core.WithCatalogViewer(ctx, viewer), titles, partial)
	if err != nil {
		return nil, err
	}
	// Completion drops successors that are no longer visible.
	complete := make(map[core.RatingKey]core.Title, len(titles))
	for _, title := range surfaceVis.Listed(core.WithCatalogViewer(ctx, viewer), titles) {
		complete[title.Key] = title
	}
	out := items[:0]
	for _, item := range items {
		if title, ok := complete[item.Title.Key]; ok {
			item.Title = title
			out = append(out, item)
		}
	}
	return out, nil
}

// continueSelector also returns the successors it loaded without full
// metadata; callers complete only the titles they hand out.
func (a *App) continueSelector(ctx context.Context, viewer *core.User, libraries []experience.Library, surfaceVis experience.Visibility, onError func(error)) (experience.Continue, map[core.RatingKey]bool, error) {
	if a.state == nil || a.catalog == nil || a.safety == nil {
		return experience.Continue{}, nil, core.ErrNotFound
	}
	filter := surfaceVis.FilterAvailable
	if filter == nil && a.availability != nil {
		filter = a.availability.FilterDiscovery
	}
	sessions := surfaceVis.Sessions
	if sessions == nil && a.playback != nil {
		sessions = a.playback.Sessions
	}
	// Visibility reads each episode's show; the walk prefetches its shows in
	// one batch. Keep a call-local map so prefetch works even when the caller
	// did not install reqmemo, and also populate reqmemo when active.
	type visibleTitle struct {
		t   *core.Title
		err error
	}
	var localMu sync.RWMutex
	local := map[core.RatingKey]visibleTitle{}
	memoKey := func(key core.RatingKey) string { return "app:visible-title:" + key.String() }
	cachedGet := func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		localMu.RLock()
		if v, ok := local[key]; ok {
			localMu.RUnlock()
			return v.t, v.err
		}
		localMu.RUnlock()
		v, err := reqmemo.Do(ctx, memoKey(key), func() (visibleTitle, error) {
			t, err := a.cachedViewerTitle(ctx, viewer, key)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return visibleTitle{}, err
			}
			return visibleTitle{t, err}, nil
		})
		if err != nil {
			return nil, err
		}
		return v.t, v.err
	}
	policy := surfaceVis.Policy
	if policy == nil {
		policy = a.safety
	}
	visibility := experienceVisibility(policy, cachedGet, filter, sessions, libraries)
	visibility.LocalMovies = surfaceVis.LocalMovies
	visibility.TitleScope = surfaceVis.TitleScope
	visibility.PrepareTitleScope = surfaceVis.PrepareTitleScope
	visibility.JudgedOnFacts = surfaceVis.JudgedOnFacts
	if surfaceVis.FilterAvailable == nil && a.availability != nil {
		visibility.JudgedOnFacts = a.availability.JudgedOnFacts
	}
	prefetch := func(ctx context.Context, keys []core.RatingKey) {
		if len(keys) == 0 {
			return
		}
		// These parent shows only participate in inherited access checks.
		var found map[core.RatingKey]core.Title
		var err error
		if visibility.PrepareTitleScope != nil && frontend.LibraryRestricted(viewer) {
			found, err = a.catalog.CachedAdmittedLocalTitles(ctx, keys)
		} else {
			found, err = a.catalog.CachedVisibilityRows(ctx, keys, core.VisibilityFacts)
		}
		if err != nil {
			return
		}
		localMu.Lock()
		for _, key := range keys {
			v := visibleTitle{err: core.ErrNotFound}
			if t, ok := found[key]; ok && t.Key == key {
				cp := t
				v = visibleTitle{t: &cp}
			}
			local[key] = v
		}
		localMu.Unlock()
		if !reqmemo.Active(ctx) {
			return
		}
		for _, key := range keys {
			localMu.RLock()
			v := local[key]
			localMu.RUnlock()
			_, _ = reqmemo.Do(ctx, memoKey(key), func() (visibleTitle, error) { return v, nil })
		}
	}
	getTitles := func(ctx context.Context, keys []core.RatingKey) []core.Title {
		if len(keys) == 0 {
			return nil
		}
		found, err := a.cachedViewerTitles(ctx, viewer, keys)
		if err == nil && visibility.PrepareTitleScope != nil && frontend.LibraryRestricted(viewer) {
			// Keep inherited title facts for restricted viewers; the prepared
			// visibility below still governs which titles can be painted.
			var missing []core.RatingKey
			for _, key := range keys {
				if _, ok := found[key]; !ok {
					missing = append(missing, key)
				}
			}
			if len(missing) > 0 {
				inherited, readErr := a.catalog.CachedAdmittedLocalTitles(ctx, missing)
				if readErr != nil {
					return nil
				}
				if found == nil {
					found = make(map[core.RatingKey]core.Title)
				}
				maps.Copy(found, inherited)
			}
		}
		if err != nil {
			return nil
		}
		out := make([]core.Title, 0, len(found))
		seen := map[core.RatingKey]bool{}
		for _, key := range keys {
			if seen[key] {
				continue
			}
			if t, ok := found[key]; ok && t.Key == key {
				seen[key] = true
				out = append(out, t)
			}
		}
		return out
	}
	grandchildren := func(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
		if a.episodeorder != nil {
			return a.episodeorder.Grandchildren(ctx, viewer, key)
		}
		return a.catalog.Grandchildren(ctx, key)
	}
	now := a.opts.fixtureNow
	if now == nil {
		now = time.Now
	}
	if sit, ok := ctx.Value(experienceSituationKey{}).(core.HomeSituation); ok && !sit.Now.IsZero() {
		now = func() time.Time { return sit.Now }
	}
	partial := make(map[core.RatingKey]bool)
	nextEpisodes := func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]*core.Title, error) {
		var skipWatchedFor *int64
		// Pending SQLite edits overlay persisted flags. Retain the state-aware
		// walk until those bounded edits have drained, without flushing here.
		if !a.state.HasPendingEpisodeWatch(viewer.ID) {
			skipWatchedFor = &viewer.ID
		}
		if needsDetails, known := visibility.FactJudge(ctx); known {
			return a.catalog.ContinueSuccessorRows(ctx, keys, skipWatchedFor, needsDetails, partial)
		}
		if skipWatchedFor == nil {
			return a.catalog.NextStoredEpisodes(ctx, keys)
		}
		return a.catalog.NextUnwatchedStoredEpisodes(ctx, viewer.ID, keys)
	}
	var source core.AvailabilitySource
	if a.resolver != nil {
		source = a.resolver
	}
	unavailable := func(ctx context.Context, title *core.Title) bool {
		return experience.SameDayUnavailable(ctx, title, now(), filter, source)
	}
	c := experience.Continue{State: a.state, Now: now, FavoriteShowsFor: a.favoriteShowsFor, GetTitles: getTitles, PrefetchTitles: prefetch, Grandchildren: grandchildren, NextEpisode: a.catalog.NextStoredEpisode, NextEpisodes: nextEpisodes, Visible: visibility.Visible, Listed: visibility.Listed,
		SameDayUnavailable: unavailable, PrepareVisibility: visibility.PrepareTitles,
		PrepareAvailability: func(ctx context.Context, titles []core.Title) func(*core.Title) bool {
			return experience.BatchSameDayUnavailable(ctx, titles, filter, func(title *core.Title) bool {
				return unavailable(ctx, title)
			})
		},
		OnError: onError,
	}
	if visibility.TitleScope == nil {
		c.SectionAllowed = func(u *core.User, kind core.MediaType) bool {
			id, ok := visibility.SectionFor(kind)
			return !ok || experience.SectionAllowed(u, id)
		}
	}
	if a.episodeorder != nil {
		c.EpisodeOrder = a.episodeorder
	}
	if a.discoveryPersonal != nil {
		c.Filter = a.discoveryPersonal.FilterContinue
		if visibility.PrepareTitleScope != nil && frontend.LibraryRestricted(viewer) {
			c.Filter = a.discoveryPersonal.FilterContinueScoped
		}
	}
	c.Filter = experience.ContinueFilter(c.State, c.Filter)
	return c, partial, nil
}

// hubDiscoverySource translates existing engine hubs at the dependency boundary;
// renderer-specific contexts do not enter the shared composer.
type hubDiscoverySource struct {
	load func(context.Context, *core.User, int) ([]core.Hub, error)
}

func (s hubDiscoverySource) Rows(ctx context.Context, viewer *core.User, limit int) ([]experience.RankedCandidate, error) {
	return rankedCandidates(s.load(ctx, viewer, limit))
}

type experienceHomeLive struct {
	*livetv.Service
	liveRowArtwork
}

func (l experienceHomeLive) OnNowN(ctx context.Context, viewer *core.User, now, until time.Time, limit int) ([]livetv.Channel, []livetv.Programme, error) {
	return l.HomeOnNow(ctx, viewer, now, until, limit)
}

func (a *App) experienceAdditionalRows(ctx context.Context, req frontend.RowRequest, playlists core.Playlists, visibility experience.Visibility) ([]frontend.Row, error) {
	composer := experience.AdditionalRows{Visibility: visibility, Restricted: a.safety.Restricted, Now: time.Now}
	if sit, ok := ctx.Value(experienceSituationKey{}).(core.HomeSituation); ok {
		composer.Now = func() time.Time { return sit.Now }
	}
	if a.availability != nil {
		composer.Availability = hubDiscoverySource{a.newlyAvailableHomeHubs}
	}
	if playlists != nil {
		composer.Playlists = playlists
	}
	if a.watchlist != nil {
		composer.Watchlist = hubDiscoverySource{func(ctx context.Context, viewer *core.User, limit int) ([]core.Hub, error) {
			lang := req.Device.Language
			if protocol := core.LiveApp(ctx); protocol == "jellyfin" || protocol == "emby" {
				// Saved personal folder identities are shared by all of the viewer's devices.
				lang = "en"
			}
			return a.watchlist.Hubs(ctx, viewer, limit, lang)
		}}
	}
	if a.discoveryPersonal != nil {
		composer.Personal = hubDiscoverySource{func(ctx context.Context, viewer *core.User, limit int) ([]core.Hub, error) {
			if core.LiveApp(ctx) == "stremio" {
				if detail, ok := visibility.FactJudge(ctx); ok {
					ctx = personalize.WithReviewProjection(ctx, core.ListRows{Facts: core.FactHomeRelease | visibility.TitleFacts(viewer), Detail: detail, OmitCredits: true, OmitAddedTime: true})
				}
			}
			return a.discoveryPersonal.Hubs(ctx, viewer, limit)
		}}
	}
	if a.livetv != nil && a.cfg.Read().LiveTV.AppsOffered() && !personalize.PlexMoviesHomeKeysOnly(ctx) {
		composer.Live = experienceHomeLive{Service: a.livetv}
	}
	return composer.Rows(ctx, req)
}

// experienceHomeFallback loads the viewer's exclusions and asks Experience for
// the cold Home shelves. Plex does not use this path.
func (a *App) experienceHomeFallback(ctx context.Context, req frontend.RowRequest, libraries []experience.Library, visibility experience.Visibility, listDisplay bool) ([]frontend.Row, error) {
	if req.Viewer == nil || a.catalog == nil || a.notInterested == nil {
		return nil, core.ErrNotAvailable
	}
	excluded, _, err := a.notInterested.Snapshot(ctx, req.Viewer)
	if err != nil {
		return nil, err
	}
	keys := make([]core.RatingKey, 0, len(excluded))
	for _, entry := range excluded {
		keys = append(keys, entry.Key)
	}
	if req.HomeFallbackOnly {
		return a.experienceHeroFallback(ctx, req, libraries, keys)
	}
	browse := func(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
		if a.availability != nil {
			filter, err := a.availability.PagingFilter(ctx, q.Filter)
			if err != nil {
				return core.Page{}, err
			}
			if visibility.Sessions != nil {
				for _, session := range visibility.Sessions() {
					if session != nil && session.UserID == req.Viewer.ID {
						filter.AvailabilityKeepKeys = append(filter.AvailabilityKeepKeys, session.Key)
					}
				}
			}
			q.Filter = filter
			q.ListDisplayFacts = listDisplay
		}
		return a.catalog.Browse(ctx, q)
	}
	return experience.ColdHomeRows(ctx, req.Viewer, libraries, visibility, req.Limit, keys, browse, a.personalRecentTitlesExcluding)
}

// experienceHeroFallback reads only the remaining slots, with art and policy
// selected before LIMIT. The row service applies owner layout and receipts.
func (a *App) experienceHeroFallback(ctx context.Context, req frontend.RowRequest, libraries []experience.Library, excluded []core.RatingKey) ([]frontend.Row, error) {
	ctx = core.WithCatalogViewer(ctx, req.Viewer)
	excluded = append(append([]core.RatingKey(nil), excluded...), req.ExcludeItems...)
	remaining := min(max(req.Limit, 1), 6)
	var rows []frontend.Row
	type source struct {
		library  experience.Library
		trending bool
	}
	sources := map[string]source{}
	candidates := []core.NeutralHomeRow{}
	for _, trending := range []bool{true, false} {
		for _, library := range libraries {
			if !experience.SectionAllowed(req.Viewer, library.ID) {
				continue
			}
			kind, purpose := "trending", frontend.RowRecommendation
			if !trending {
				kind, purpose = "recently-added", frontend.RowRecentlyAdded
			}
			id := "vela.hero." + kind + "." + strconv.Itoa(library.ID)
			sources[id] = source{library: library, trending: trending}
			candidates = append(candidates, core.NeutralHomeRow{ID: id, Kind: kind, Purpose: purpose, Type: library.Type, ItemCount: remaining})
		}
	}
	// Apply owner source controls before spending slots or querying a hidden
	// source, so a disabled trending row can still fill from recent releases.
	situation, _ := ctx.Value(experienceSituationKey{}).(core.HomeSituation)
	if situation.Now.IsZero() {
		situation = situationFor(req)
	}
	allowed, err := a.personalize.FinalizeNeutralHomeFill(ctx, req.Viewer, situation, "home", candidates)
	if err != nil {
		return nil, err
	}
	for _, candidate := range allowed {
		if remaining == 0 {
			break
		}
		source := sources[candidate.ID]
		filter := core.Filter{Type: source.library.Type, KnownAddedDate: true, MaxContentRating: req.Viewer.MaxContentRating, ExcludeKeys: excluded}
		if a.availability != nil {
			filter, err = a.availability.PagingFilter(ctx, filter)
			if err != nil {
				return nil, err
			}
		}
		items, err := a.catalog.HeroCandidates(ctx, filter, remaining, source.trending)
		if err != nil {
			return nil, err
		}
		row := frontend.Row{ID: candidate.ID, Kind: candidate.Kind, Purpose: candidate.Purpose, Title: candidate.Kind}
		for n := range items {
			row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &items[n]})
			excluded = append(excluded, items[n].Key)
		}
		remaining -= len(items)
		if len(items) > 0 {
			rows = append(rows, row)
		}
	}
	return rows, nil
}
