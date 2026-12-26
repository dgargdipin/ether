package plex

import (
	"context"
	"reflect"
	"sync"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// AccessPolicy adds owner-defined restrictions to the mandatory title guard.
type AccessPolicy = frontend.AccessPolicy

func (s *Server) saferFetchCount(u *frontend.User, want int) int {
	if want <= 0 || !s.needPlexRatingFilter(u) {
		return want
	}
	n := want * 2
	if extra := want + 24; n > extra {
		n = extra
	}
	if n > 200 {
		n = 200
	}
	return n
}

func (s *Server) takeVisible(ctx context.Context, u *frontend.User, ts []frontend.Title, want int) []frontend.Title {
	out := s.visibleTitles(ctx, u, ts)
	if want > 0 && len(out) > want {
		return out[:want]
	}
	return out
}

func (s *Server) catalogBrowse(ctx context.Context, q frontend.BrowseQuery) (frontend.Page, error) {
	if s.plexMetaOn() {
		q.Filter.SaferPlexRating = true
	}
	return s.catalog().Browse(ctx, q)
}

func (s *Server) visibleTitles(ctx context.Context, u *frontend.User, ts []frontend.Title) []frontend.Title {
	return s.visibleTitlesWithCtx(ctx, s.visibilityCtx(ctx), u, ts)
}

func (s *Server) visibleTitlesWithCtx(ctx context.Context, vis frontend.Visibility, u *frontend.User, ts []frontend.Title) []frontend.Title {
	_, allowed := s.admitVisibleTitles(ctx, vis, u, ts)
	return allowed
}

func (s *Server) admitVisibleTitles(ctx context.Context, vis frontend.Visibility, u *frontend.User, ts []frontend.Title) (context.Context, []frontend.Title) {
	ctx = s.withRatingBatch(ctx, u, ts)
	hasPlugin := false
	for i := range ts {
		if s.isExpKindKey(ts[i].Key) {
			hasPlugin = true
			break
		}
	}
	if hasPlugin {
		catalog := make([]frontend.Title, 0, len(ts))
		for i := range ts {
			if !s.isExpKindKey(ts[i].Key) {
				catalog = append(catalog, ts[i])
			}
		}
		ctx, allowedCat := s.admitVisibleTitles(ctx, vis, u, catalog)
		catOK := make(map[frontend.RatingKey]bool, len(allowedCat))
		for i := range allowedCat {
			catOK[allowedCat[i].Key] = true
		}
		out := make([]frontend.Title, 0, len(ts))
		for i := range ts {
			if s.isExpKindKey(ts[i].Key) {
				if s.canSeePluginTitle(ctx, u, &ts[i]) {
					out = append(out, ts[i])
				}
			} else if catOK[ts[i].Key] {
				out = append(out, ts[i])
			}
		}
		return ctx, out
	}
	ctx, out := vis.AdmitTitles(ctx, u, ts)
	kept := out[:0]
	for i := range out {
		if s.plexMetaRatingAllowed(ctx, u, &out[i]) {
			kept = append(kept, out[i])
		}
	}
	return ctx, kept
}

func (s *Server) titleAllowed(ctx context.Context, u *frontend.User, t *frontend.Title) bool {
	return frontend.TitleAllowedContext(ctx, s.policy(), u, t) && s.plexMetaRatingAllowed(ctx, u, t)
}

func titleInSectionType(titleType, sectionType frontend.MediaType) bool {
	switch sectionType {
	case frontend.TypeMovie:
		return titleType == frontend.TypeMovie
	case frontend.TypeShow:
		switch titleType {
		case frontend.TypeShow, frontend.TypeSeason, frontend.TypeEpisode:
			return true
		}
		return false
	default:
		return sectionType != "" && titleType == sectionType
	}
}

func (s *Server) visibilityWithSectionFor(sectionFor func(frontend.MediaType) (int, bool)) frontend.Visibility {
	v := frontend.Visibility{Policy: s.policy(), FilterAvailable: s.filterAvailable(), JudgedOnFacts: s.judgedOnFacts(),
		SectionFor: sectionFor}
	if s.catalog() != nil {
		v.GetTitle = s.seriesTitle
	}
	if s.playback() != nil {
		v.Sessions = s.playback().Sessions
	}
	return v
}

func (s *Server) visibility() frontend.Visibility {
	return s.visibilityCtx(context.Background())
}

func (s *Server) visibilityCtx(ctx context.Context) frontend.Visibility {
	// Resolve the published sections once per Visibility (and per request
	// via reqmemo when ctx carries one): title checks run for every row of a
	// hub or batch, and each section listing reads published libraries again.
	var once sync.Once
	var movie, show Section
	var movieOK, showOK bool
	sectionFor := func(t frontend.MediaType) (int, bool) {
		once.Do(func() {
			secs := s.getSectionsCtx(ctx)
			for _, sec := range secs {
				if isKindSection(sec) {
					continue
				}
				if !movieOK && sec.Type == frontend.TypeMovie {
					movie, movieOK = sec, true
				}
				if !showOK && sec.Type == frontend.TypeShow {
					show, showOK = sec, true
				}
			}
			for _, sec := range secs {
				if !movieOK && (sec.Type == frontend.TypeMovie || sec.Mixed) {
					movie, movieOK = sec, true
				}
				if !showOK && (sec.Type == frontend.TypeShow || sec.Mixed) {
					show, showOK = sec, true
				}
			}
		})
		switch t {
		case frontend.TypeShow, frontend.TypeSeason, frontend.TypeEpisode:
			return show.ID, showOK
		}
		return movie.ID, movieOK
	}
	vis := s.visibilityWithSectionFor(sectionFor)
	if reader, ok := s.exp().(frontend.LocalMovieReader); ok {
		vis.LocalMovies = reader.ReadLocalMovieTitles
	}
	if _, ok := s.exp().(frontend.LibraryScopeReader); ok {
		vis.PrepareTitleChecks = s.preparePlaybackTitleScopes
		vis.TitleScope = func(ctx context.Context, u *frontend.User, t *frontend.Title) (context.Context, bool) {
			id, ok := sectionFor(t.Type)
			video := titleInSectionType(t.Type, frontend.TypeMovie) || titleInSectionType(t.Type, frontend.TypeShow)
			if !video {
				return ctx, !ok || frontend.SectionAllowed(u, id)
			}
			if u == nil || u.IsOwner || len(u.AllowedLibraries) == 0 {
				return ctx, ok
			}
			if batch, ok := ctx.Value(playbackTitleScopesKey{}).(playbackTitleScopes); ok && batch.viewer == u {
				if proof, found := batch.titles[t.Key]; found {
					if proof.scoped {
						ctx = frontend.WithLibraryVisibilityScope(ctx, proof.filter)
					}
					return ctx, proof.allowed
				}
			}
			a, libs := s.playbackSections(ctx, u, []frontend.Title{*t})
			sec, allowed := a.byLib[libs[t.Key]]
			if !allowed {
				return ctx, false
			}
			return s.withSectionVisibilityScope(ctx, sec, u), true
		}
	}
	return vis
}

// sectionVisibility scopes visibility to one section's media type and library
// authorization: titles of any other media type are rejected, and library
// access is checked against sec.ID rather than the canonical section for that
// media type.
func (s *Server) sectionVisibility(ctx context.Context, sec Section) frontend.Visibility {
	if sec.ID == 0 {
		return s.visibilityCtx(ctx)
	}
	return s.visibilityWithSectionFor(func(t frontend.MediaType) (int, bool) {
		if sec.Mixed && (titleInSectionType(t, frontend.TypeMovie) || titleInSectionType(t, frontend.TypeShow)) {
			return sec.ID, true
		}
		if titleInSectionType(t, sec.Type) {
			return sec.ID, true
		}
		return 0, false
	})
}

// openableTitles is the common row/detail admission decision. A pinned shelf
// retains its availability cut, but never bypasses current authorization.
func (s *Server) openableTitles(ctx context.Context, u *frontend.User, ts []frontend.Title, pinned bool) []frontend.Title {
	return s.openableTitlesWith(ctx, s.visibilityCtx(ctx), u, ts, pinned)
}

func (s *Server) openableTitlesWith(ctx context.Context, vis frontend.Visibility, u *frontend.User, ts []frontend.Title, pinned bool) []frontend.Title {
	ctx, titles, finish := s.prepareOpenableTitles(ctx, vis, u, ts)
	if !pinned && len(titles) > 0 {
		titles = vis.Available(ctx, u, titles)
	}
	return finish(titles)
}

// prepareOpenableTitles keeps the page's policy and ordering around an
// availability check that can be shared by several pages.
func (s *Server) prepareOpenableTitles(ctx context.Context, vis frontend.Visibility, u *frontend.User, ts []frontend.Title) (context.Context, []frontend.Title, func([]frontend.Title) []frontend.Title) {
	_, local := localLibraryScope(ctx)
	ctx = s.withRatingBatch(ctx, u, ts)
	// Plugin and personal items are authorized by the Experience when projected;
	// the catalogue openability and built-in visibility checks do not know them,
	// so keep them without those filters (spec §6.4).
	orig := ts
	var hasKind bool
	var catalog []frontend.Title
	for i := range ts {
		if s.isExpKindKey(ts[i].Key) {
			hasKind = true
		} else {
			catalog = append(catalog, ts[i])
		}
	}
	// Keep the prepared proof for inherited checks after availability filtering.
	if len(catalog) > 0 {
		ctx, catalog = s.admitVisibleTitles(ctx, vis, u, catalog)
		ctx = s.withSeriesRows(ctx, u, catalog)
	}
	return ctx, catalog, func(available []frontend.Title) []frontend.Title {
		playable := make([]frontend.Title, 0, len(available))
		for _, t := range available {
			_, admitted := shelfMember(ctx, t.Key)
			if (local || admitted || s.admittedTitle(&t) || vis.LocalMovieAllowed(ctx, u, t.Key)) && vis.Playable(ctx, u, &t) {
				playable = append(playable, t)
			}
		}
		if !hasKind {
			return playable
		}
		catOK := make(map[frontend.RatingKey]bool, len(playable))
		for _, t := range playable {
			catOK[t.Key] = true
		}
		out := make([]frontend.Title, 0, len(orig))
		for i := range orig {
			if s.isExpKindKey(orig[i].Key) {
				if s.canSeePluginTitle(ctx, u, &orig[i]) {
					out = append(out, orig[i])
				}
			} else if catOK[orig[i].Key] {
				out = append(out, orig[i])
			}
		}
		return out
	}
}

func (s *Server) visibleTitle(ctx context.Context, u *frontend.User, t *frontend.Title) bool {
	return s.visibleTitleWith(ctx, s.visibilityCtx(ctx), u, t)
}

// visibleTitleWith is visibleTitle through vis (s.visibility() with a
// caller's own show lookup).
func (s *Server) visibleTitleWith(ctx context.Context, vis frontend.Visibility, u *frontend.User, t *frontend.Title) bool {
	if t == nil {
		return false
	}
	if vis.LocalMovieAllowed(ctx, u, t.Key) {
		return s.plexMetaRatingAllowed(ctx, u, t)
	}
	if _, local := localLibraryScope(ctx); !local && !s.admittedTitle(t) {
		return false
	}
	if _, pinned := shelfMember(ctx, t.Key); pinned {
		return vis.TitleAllowedContext(ctx, u, t) && s.plexMetaRatingAllowed(ctx, u, t)
	}
	return vis.Visible(ctx, u, t) && s.plexMetaRatingAllowed(ctx, u, t)
}

// visibleCreditTitles checks the same policy as visibleTitleWith and groups
// availability reads by library scope. The search supplies one row per key.
func (s *Server) visibleCreditTitles(ctx context.Context, vis frontend.Visibility, u *frontend.User, titles []frontend.Title) map[frontend.RatingKey]bool {
	type scopedCredits struct {
		ctx    context.Context
		scope  frontend.Filter
		scoped bool
		titles []frontend.Title
	}
	var groups []scopedCredits
	visible := make(map[frontend.RatingKey]bool, len(titles))
	_, local := localLibraryScope(ctx)
	ctx = frontend.WithCatalogViewer(ctx, u)
	if policy, ok := vis.Policy.(frontend.VisibilityEvidencePreparer); ok && len(titles) > 0 {
		ctx = policy.PrepareVisibilityEvidence(ctx, u, titles)
	}
	// Each title below is checked under its own library scope. The
	// request's admission then reads every one of these movies once per
	// scope, never once per title.
	ctx = vis.PrepareLocalMovies(ctx, u, titles)
	rowVis := vis
	if vis.TitleScope != nil {
		rowVis.TitleScope, rowVis.SectionFor = nil, nil
	}
	if vis.TitleScope != nil && u != nil && !u.IsOwner && len(u.AllowedLibraries) > 0 {
		s.playbackSections(ctx, u, titles)
	}
	for i := range titles {
		title := &titles[i]
		if !local && !s.admittedTitle(title) {
			continue
		}
		if _, pinned := shelfMember(ctx, title.Key); pinned {
			if vis.TitleAllowedContext(ctx, u, title) && s.plexMetaRatingAllowed(ctx, u, title) {
				visible[title.Key] = true
			}
			continue
		}
		rowCtx := ctx
		if vis.TitleScope != nil {
			var ok bool
			rowCtx, ok = vis.TitleScope(ctx, u, title)
			if !ok {
				continue
			}
		}
		if !rowVis.Playable(rowCtx, u, title) || !s.plexMetaRatingAllowed(ctx, u, title) {
			continue
		}
		scope, scoped := frontend.LibraryVisibilityScope(rowCtx)
		// Plex's TitleScope only overrides the library visibility scope.
		j := 0
		for ; j < len(groups); j++ {
			if groups[j].scoped == scoped && (!scoped || reflect.DeepEqual(groups[j].scope, scope)) {
				break
			}
		}
		if j == len(groups) {
			groups = append(groups, scopedCredits{ctx: rowCtx, scope: scope, scoped: scoped})
		}
		groups[j].titles = append(groups[j].titles, *title)
	}
	for _, group := range groups {
		for _, title := range vis.Available(group.ctx, u, group.titles) {
			visible[title.Key] = true
		}
	}
	return visible
}

func (s *Server) futurePlaybackTitle(t *frontend.Title) bool {
	pins, ok := s.catalog().(frontend.PlaybackPinsCatalog)
	return t != nil && t.IsFutureRelease(s.now()) && (!ok || !pins.HasPlaybackPin(t.Key))
}

// admittedTitle shares a cheap predicate over facts the source already loaded.
func (s *Server) admittedTitle(t *frontend.Title) bool {
	if t == nil || s.futurePlaybackTitle(t) {
		return false
	}
	if catalog, ok := s.catalog().(frontend.TitleOpenabilityCatalog); ok {
		return catalog.TitleOpenable(t)
	}
	return !t.Adult
}

func (s *Server) playableTitle(ctx context.Context, u *frontend.User, t *frontend.Title) bool {
	if t != nil && (t.MediaClass == frontend.MediaClassBook || t.MBItemType == "Book") {
		return false
	}
	return s.visibilityCtx(ctx).Playable(ctx, u, t) && s.plexMetaRatingAllowed(ctx, u, t)
}

// pluginAwarePlayable is playableTitle for plugin and personal items. A plugin
// or personal item's canonical library is its own; the visibility policy's
// SectionFor maps a projected MediaType onto a built-in section, which would
// wrongly test an item against Movies or TV Shows. Such items are authorized by
// the Experience when the metadata lookup succeeds (it checks the viewer
// against the owning library), so no built-in section check applies.
func (s *Server) pluginAwarePlayable(ctx context.Context, u *frontend.User, t *frontend.Title) bool {
	if t != nil && (t.MediaClass == frontend.MediaClassBook || t.MBItemType == "Book") {
		return false
	}
	if t != nil && s.isExpKindKey(t.Key) {
		return s.plexMetaRatingAllowed(ctx, u, t)
	}
	return s.playableTitle(ctx, u, t)
}
func (s *Server) availableForViewer(ctx context.Context, u *frontend.User, ts []frontend.Title) []frontend.Title {
	hasPlugin := false
	for i := range ts {
		if s.isExpKindKey(ts[i].Key) {
			hasPlugin = true
			break
		}
	}
	if !hasPlugin {
		return s.visibilityCtx(ctx).Available(ctx, u, ts)
	}
	catalog := make([]frontend.Title, 0, len(ts))
	for i := range ts {
		if !s.isExpKindKey(ts[i].Key) {
			catalog = append(catalog, ts[i])
		}
	}
	avail := s.visibilityCtx(ctx).Available(ctx, u, catalog)
	catOK := make(map[frontend.RatingKey]bool, len(avail))
	for i := range avail {
		catOK[avail[i].Key] = true
	}
	out := make([]frontend.Title, 0, len(ts))
	for i := range ts {
		if s.isExpKindKey(ts[i].Key) || catOK[ts[i].Key] {
			out = append(out, ts[i])
		}
	}
	return out
}

func (s *Server) viewerRestricted(u *frontend.User) bool {
	return frontend.ViewerRestricted(s.policy(), u)
}

type seriesRowsKey struct{}

// withSeriesRows reads the series of a list's episodes and seasons in one
// batch, for the Playable checks of the list and of its rendering (which
// otherwise load them one by one; On Deck: hundreds of shows). They are read
// from the mirror as visibility rows, with the facts u's policy reads, not
// as full titles, and seriesTitle answers from them: a list never waits on
// a provider refresh of a show. Plex's own detail cache reads the shows it
// renders in full separately (titleCache). A catalogue without visibility
// rows preloads the series into its title cache instead.
func (s *Server) withSeriesRows(ctx context.Context, u *frontend.User, ts []frontend.Title) context.Context {
	have, _ := ctx.Value(seriesRowsKey{}).(map[frontend.RatingKey]frontend.Title)
	var shows, pluginShows []frontend.RatingKey
	seen := map[frontend.RatingKey]bool{}
	for i := range ts {
		if k := ts[i].ShowKey; k != 0 && !seen[k] {
			seen[k] = true
			if _, ok := have[k]; !ok {
				if s.isExpKindKey(k) {
					pluginShows = append(pluginShows, k)
				} else {
					shows = append(shows, k)
				}
			}
		}
	}
	if batch, ok := s.exp().(frontend.TitleBatchReader); ok && len(pluginShows) > 0 {
		parents, _ := batch.BatchTitles(ctx, u, pluginShows)
		merged := make(map[frontend.RatingKey]frontend.Title, len(have)+len(pluginShows))
		for k, t := range have {
			merged[k] = t
		}
		for _, k := range pluginShows {
			merged[k] = frontend.Title{}
		}
		for _, t := range parents {
			if sec, ok := s.sectionForLibraryCtx(ctx, t.LibraryID); t.LibraryID == 0 || ok && s.canSeeSectionCtx(ctx, u, sec.ID) {
				merged[t.Key] = t
			}
		}
		have = merged
		ctx = context.WithValue(ctx, seriesRowsKey{}, have)
	}
	if len(shows) == 0 {
		return ctx
	}
	if _, local := localLibraryScope(ctx); local {
		if reader, ok := s.catalog().(frontend.ShowParentResolver); ok {
			parents, _ := reader.ResolveShowParents(ctx, shows)
			merged := make(map[frontend.RatingKey]frontend.Title, len(have)+len(shows))
			for k, t := range have {
				merged[k] = t
			}
			for _, k := range shows {
				merged[k] = parents[k]
			}
			return context.WithValue(ctx, seriesRowsKey{}, merged)
		}
	}
	if rows, ok := s.catalog().(frontend.VisibilityRowsCatalog); ok {
		parents, err := rows.CachedVisibilityRows(ctx, shows, s.visibilityCtx(ctx).TitleFacts(u))
		if err == nil {
			merged := make(map[frontend.RatingKey]frontend.Title, len(have)+len(shows))
			for k, t := range have {
				merged[k] = t
			}
			// An absent parent is a result of this batch too. A later card must
			// not retry its lookup one at a time.
			for _, k := range shows {
				merged[k] = parents[k]
			}
			return context.WithValue(ctx, seriesRowsKey{}, merged)
		}
	}
	if pre, ok := s.catalog().(frontend.StoredTitlePreloader); ok && len(shows) > 1 {
		pre.PreloadStored(ctx, shows)
	}
	return ctx
}

// seriesTitle is the series lookup of s.visibility() (Playable): a series
// withSeriesRows read for this request, else artworkTitle.
func (s *Server) seriesTitle(ctx context.Context, key frontend.RatingKey) (*frontend.Title, error) {
	if rows, _ := ctx.Value(seriesRowsKey{}).(map[frontend.RatingKey]frontend.Title); rows != nil {
		if t, ok := rows[key]; ok {
			if t.Key == 0 {
				return nil, frontend.ErrNotFound
			}
			return &t, nil
		}
	}
	return s.artworkTitle(ctx, key)
}
