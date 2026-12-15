package catalog

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// pageCursorTTL bounds how long a key-order page end is remembered for the
// next sequential page. A client walking a whole section (Tracearr) pages
// for far longer than one cache minute, and background catalogue writes
// bump the generation throughout; a cursor that dies with either stamp
// sends every later page back to an OFFSET scan over all prior rows.
const pageCursorTTL = 10 * time.Minute

func pageCursorLive(cur cachedBrowse, gen uint64, minute int64) bool {
	if len(cur.page.Items) != 1 {
		return false
	}
	if cur.gen == gen && cur.minute == minute {
		return true
	}
	return !cur.at.IsZero() && time.Since(cur.at) < pageCursorTTL
}

// Key bounds for show, season and episode rating keys.
var (
	showKeyStart    = int64(core.KindShow)*1_000_000_000_000_000 - 1
	showKeyEnd      = int64(core.KindShow+1) * 1_000_000_000_000_000
	episodeKeyStart = int64(core.KindEpisode)*1_000_000_000_000_000 - 1
	episodeKeyEnd   = int64(core.KindEpisode+1) * 1_000_000_000_000_000
	seasonKeyStart  = int64(core.KindSeason)*1_000_000_000_000_000 - 1
	seasonKeyEnd    = int64(core.KindSeason+1) * 1_000_000_000_000_000
)

// Stored episode key pages include the allocated range.
func (c *Catalog) storedEpisodeKeyEnd() int64 {
	if c.canProjectAlternateOrders() {
		return core.AllocatedEpisodeBase + core.AllocatedKeyMaxSeq
	}
	return episodeKeyEnd
}

func (c *Catalog) storedChildCursorShow(ctx context.Context, after core.RatingKey) (int64, error) {
	if after == 0 {
		return showKeyStart + 1, nil
	}
	if !after.Allocated() {
		return int64(core.ShowKey(after.TMDB())), nil
	}
	parents, err := c.ChildAncestry(ctx, []core.RatingKey{after})
	if err != nil {
		return 0, err
	}
	if lineage := parents[after]; lineage.ShowKey != 0 {
		return int64(lineage.ShowKey), nil
	}
	return showKeyStart + 1, nil
}

// storedShowScoped reports whether f narrows the admitted series by library,
// tab or preview rules, a catalogue source or a collection. Scoped key-order
// episode and season reads drive from the admitted series in key order rather
// than probing every stored episode in the catalogue.
func storedShowScoped(f core.Filter) bool {
	if f.IncludeKeys != nil {
		return false // Drive from the requested children and probe their series.
	}
	return f.EpisodeShowKey != 0 || len(f.ExtraRules) > 0 || (f.ExtraFallback != "" && f.ExtraFallback != "show") ||
		len(f.TabRules) > 0 || (f.TabFallback != "" && f.TabFallback != "show") ||
		len(f.PreviewRules) > 0 || (f.PreviewFallback != "" && f.PreviewFallback != "show") ||
		(f.RuleVisibility != "" && f.RuleVisibility != "all") || f.ApplyCanonicalInPreview ||
		hasCollectionMembers(f) || hasRestrictedCatalogueSources(f.CatalogueSources)
}

// hasIndexedChildFilter reports whether f constrains episode rows on a
// column with an episode index, where driving from all series via
// catalog_titles_episode_counts would scan more than the child-first path.
func hasIndexedChildFilter(f core.Filter) bool {
	return len(f.PlayableResolutions) > 0 || len(f.ExcludePlayableResolutions) > 0 || f.UpdatedAfter != 0 || f.UpdatedBefore != 0 ||
		f.AddedAfter != 0 || f.AddedBefore != 0 || len(f.ReleasedFilters) > 0 ||
		f.YearFrom > 0 || f.YearTo > 0 || len(f.Years) > 0 ||
		f.Query != "" || len(f.TitleFilters) > 0 ||
		sortNameRangeOf(f).bounded
}

// emptyStoredChildPage preserves the offset-relative total for NoTotal reads.
func emptyStoredChildPage(q core.BrowseQuery) core.Page {
	page := core.Page{Items: []core.Title{}}
	if q.NoTotal {
		page.Total = max(q.Offset, 0)
	}
	return page
}

func (c *Catalog) storedBrowseUncacheable(f core.Filter) bool {
	return filterHasViewerState(f) || hasCollectionMembers(f) || c.hasLiveCollectionLabels(f)
}

func hasCollectionMembers(f core.Filter) bool {
	return f.CollectionMembers != 0 || groupHasCollectionMembers(f.Group)
}

func groupHasCollectionMembers(g *core.FilterGroup) bool {
	if g == nil {
		return false
	}
	if g.Filter != nil && hasCollectionMembers(*g.Filter) {
		return true
	}
	for i := range g.Children {
		if groupHasCollectionMembers(&g.Children[i]) {
			return true
		}
	}
	return false
}

// splitStoredFilter separates a child browse filter (episode or season) into
// the parent-series filter (t) and any child-level conditions.
func splitStoredFilter(f core.Filter, childKind core.KeyKind) (show core.Filter, childExclude []core.RatingKey) {
	show = core.Filter{
		Topic:                   f.Topic,
		LocalOnly:               f.LocalOnly,
		CatalogCandidates:       f.CatalogCandidates,
		ManualLibraryID:         f.ManualLibraryID,
		CatalogViewerID:         f.CatalogViewerID,
		CatalogRuleRevision:     f.CatalogRuleRevision,
		KnownAddedDate:          f.KnownAddedDate,
		GatePolicy:              f.GatePolicy,
		ShowGateCutoff:          f.ShowGateCutoff,
		GateShowAired:           f.GateShowAired,
		EpisodeGateCutoff:       f.EpisodeGateCutoff,
		GateNow:                 f.GateNow,
		GateRev:                 f.GateRev,
		GateSeedCutoff:          f.GateSeedCutoff,
		HiddenMovieSeq:          f.HiddenMovieSeq,
		HiddenShowSeq:           f.HiddenShowSeq,
		RuleVisibility:          f.RuleVisibility,
		ApplyCanonicalInPreview: f.ApplyCanonicalInPreview,
		PreviewRules:            f.PreviewRules,
		PreviewFallback:         f.PreviewFallback,
		ExtraRules:              f.ExtraRules,
		ExtraFallback:           f.ExtraFallback,
		TabRules:                f.TabRules,
		TabFallback:             f.TabFallback,
		CollectionMembers:       f.CollectionMembers,
		CatalogueSources:        f.CatalogueSources,
		ExcludeGenres:           f.ExcludeGenres,
		ExcludeKeywords:         f.ExcludeKeywords,
		RequireAnyTags:          f.RequireAnyTags,
		ExcludeTags:             f.ExcludeTags,
		AnyOwnerTag:             f.AnyOwnerTag,
		RequireViewerTags:       f.RequireViewerTags,
		Type:                    core.TypeShow,
		StepAsideProtocol:       f.StepAsideProtocol,
		StepAsideRevision:       f.StepAsideRevision,
		StepAsideKeepKeys:       f.StepAsideKeepKeys,
		Genres:                  f.Genres,
		Anime:                   f.Anime,
		Kids:                    f.Kids,
		Tags:                    f.Tags,
		Keywords:                f.Keywords,
		Languages:               f.Languages,
		Countries:               f.Countries,
		ExcludeCountries:        f.ExcludeCountries,
		ContentRatings:          f.ContentRatings,
		ExcludeContentRatings:   f.ExcludeContentRatings,
		MaxContentRating:        f.MaxContentRating,
		Collection:              f.Collection,
		Collections:             f.Collections,
		ExcludeCollections:      f.ExcludeCollections,
		MinContentRating:        f.MinContentRating,
		IncludeCollectionNames:  f.IncludeCollectionNames,
		ExcludeCollectionNames:  f.ExcludeCollectionNames,
		SaferPlexRating:         f.SaferPlexRating,
		Person:                  f.Person,
		Credits:                 f.Credits,
		Studio:                  f.Studio,
		StudioFilters:           f.StudioFilters,
	}
	for _, k := range f.ExcludeKeys {
		switch k.Kind() {
		case childKind:
			childExclude = append(childExclude, k)
		default:
			show.ExcludeKeys = append(show.ExcludeKeys, k)
		}
	}
	return show, childExclude
}

func (c *Catalog) childFilterConds(alias string, f core.Filter, childExclude []core.RatingKey) ([]string, []any) {
	var conds []string
	var args []any
	if resolution, values := c.playableResolutionSQL(alias, f); resolution != "" {
		conds = append(conds, resolution)
		args = append(args, values...)
	}
	if f.IncludeKeys != nil {
		if len(f.IncludeKeys) == 0 {
			return []string{"1=0"}, nil
		}
		cond, keys := c.keyMembership(alias+".key", false, f.IncludeKeys)
		conds = append(conds, cond)
		args = append(args, keys...)
	}
	if alias == "e" && !ownedLibrarySource(f) {
		if ec, ea := episodeGateSQL(alias, f, c.now().Unix()); ec != "" {
			conds = append(conds, c.orPlaybackPin(alias, ec))
			args = append(args, ea...)
		}
	}
	if alias == "e" && !ownedLibrarySource(f) && f.HiddenEpisodeSeq != 0 {
		clause := "NOT EXISTS (SELECT 1 FROM availability_hidden ah WHERE ah.kind='episode' AND ah.from_seq<=? AND ah.to_seq>? AND ah.rating_key=" + alias + ".key)"
		args = append(args, f.HiddenEpisodeSeq, f.HiddenEpisodeSeq)
		if len(f.AvailabilityKeepKeys) > 0 {
			clause = "(" + clause + " OR " + alias + ".key IN (" + placeholders(len(f.AvailabilityKeepKeys)) + "))"
			for _, key := range f.AvailabilityKeepKeys {
				args = append(args, key)
			}
		}
		conds = append(conds, c.orPlaybackPin(alias, clause))
	}
	if cond, a := c.stepAsideCondition(alias+".show_key", f); cond != "" {
		conds = append(conds, cond)
		args = append(args, a...)
	}
	if len(childExclude) > 0 {
		cond, keys := c.keyMembership(alias+".key", true, childExclude)
		conds = append(conds, cond)
		args = append(args, keys...)
	}
	if f.UpdatedAfter != 0 {
		conds = append(conds, alias+".fetched_at>=?")
		args = append(args, f.UpdatedAfter)
	}
	if f.UpdatedBefore != 0 {
		conds = append(conds, alias+".fetched_at<=? AND "+alias+".fetched_at>0")
		args = append(args, f.UpdatedBefore)
	}
	if f.AddedAfter != 0 {
		conds = append(conds, alias+".release_known=1 AND "+alias+".released_ts>=?")
		args = append(args, f.AddedAfter)
	}
	if f.AddedBefore != 0 {
		conds = append(conds, alias+".release_known=1 AND "+alias+".released_ts<=?")
		args = append(args, f.AddedBefore)
	}
	if f.YearFrom > 0 {
		conds = append(conds, alias+".year>=?")
		args = append(args, f.YearFrom)
	}
	if f.YearTo > 0 {
		conds = append(conds, alias+".year<=? AND "+alias+".year>0")
		args = append(args, f.YearTo)
	}
	if f.MinRating > 0 {
		conds = append(conds, alias+".rating>=?")
		args = append(args, f.MinRating)
	}
	if f.MaxRuntime > 0 {
		conds = append(conds, alias+".runtime_sec>0 AND "+alias+".runtime_sec<=?")
		args = append(args, int64(f.MaxRuntime.Seconds()))
	}
	if f.MinRuntime > 0 {
		conds = append(conds, alias+".runtime_sec>=?")
		args = append(args, int64(f.MinRuntime.Seconds()))
	}
	if cond, condArgs := c.childSortNameCond(alias, sortNameRangeOf(f)); cond != "" {
		conds = append(conds, cond)
		args = append(args, condArgs...)
	}
	if len(f.Years) > 0 {
		conds = append(conds, alias+".year IN ("+placeholders(len(f.Years))+")")
		for _, y := range f.Years {
			args = append(args, y)
		}
	}
	if len(f.ExcludeYears) > 0 {
		conds = append(conds, alias+".year>0 AND "+alias+".year NOT IN ("+placeholders(len(f.ExcludeYears))+")")
		for _, y := range f.ExcludeYears {
			args = append(args, y)
		}
	}
	if f.MaxRating > 0 {
		conds = append(conds, alias+".rating>0 AND "+alias+".rating<=?")
		args = append(args, f.MaxRating)
	}
	if len(f.ExcludeRatings) > 0 {
		conds = append(conds, alias+".rating>0 AND "+alias+".rating NOT IN ("+placeholders(len(f.ExcludeRatings))+")")
		for _, r := range f.ExcludeRatings {
			args = append(args, r)
		}
	}
	if len(f.ExcludeRuntimes) > 0 {
		conds = append(conds, alias+".runtime_sec>0 AND "+alias+".runtime_sec NOT IN ("+placeholders(len(f.ExcludeRuntimes))+")")
		for _, d := range f.ExcludeRuntimes {
			args = append(args, int64(d.Seconds()))
		}
	}
	if f.Query != "" {
		match, matchArgs := c.titleMatch(alias+".", f.Query)
		conds = append(conds, match)
		args = append(args, matchArgs...)
	}
	d := store.DialectOf(c.db)
	for _, tf := range f.TitleFilters {
		val := strings.ToLower(tf.Value)
		switch tf.Op {
		case "==":
			pred, fArgs := store.FoldShadowEqSQL(d, alias+".title", alias+".title_fold", val)
			conds = append(conds, pred)
			args = append(args, fArgs...)
		case "!==":
			pred, fArgs := store.FoldShadowEqSQL(d, alias+".title", alias+".title_fold", val)
			conds = append(conds, "NOT ("+pred+")")
			args = append(args, fArgs...)
		case "!=":
			pat := "%" + escapeLike(val) + "%"
			pred, fArgs := store.FoldShadowLikeSQL(d, alias+".title", alias+".title_fold", pat)
			conds = append(conds, "NOT ("+pred+")")
			args = append(args, fArgs...)
		case "<=":
			pat := escapeLike(val) + "%"
			pred, fArgs := store.FoldShadowLikeSQL(d, alias+".title", alias+".title_fold", pat)
			conds = append(conds, pred)
			args = append(args, fArgs...)
		case ">=":
			pat := "%" + escapeLike(val)
			pred, fArgs := store.FoldShadowLikeSQL(d, alias+".title", alias+".title_fold", pat)
			conds = append(conds, pred)
			args = append(args, fArgs...)
		default:
			match, matchArgs := c.titleMatch(alias+".", tf.Value)
			conds = append(conds, match)
			args = append(args, matchArgs...)
		}
	}
	for _, rf := range f.ReleasedFilters {
		const day = 86400
		switch rf.Op {
		case "<<":
			conds = append(conds, alias+".released_ts<?")
			args = append(args, rf.Unix)
		case "<=":
			end := rf.Unix
			if rf.SpanDay {
				end += day - 1
			}
			conds = append(conds, alias+".released_ts<=?")
			args = append(args, end)
		case ">>":
			conds = append(conds, alias+".released_ts>?")
			args = append(args, rf.Unix)
		case ">=":
			conds = append(conds, alias+".released_ts>=?")
			args = append(args, rf.Unix)
		case "!=", "!==":
			if rf.SpanDay {
				conds = append(conds, "("+alias+".released_ts<? OR "+alias+".released_ts>=?)")
				args = append(args, rf.Unix, rf.Unix+day)
			} else {
				conds = append(conds, alias+".released_ts<>?")
				args = append(args, rf.Unix)
			}
		default:
			if rf.SpanDay {
				conds = append(conds, alias+".released_ts>=? AND "+alias+".released_ts<?")
				args = append(args, rf.Unix, rf.Unix+day)
			} else {
				conds = append(conds, alias+".released_ts=?")
				args = append(args, rf.Unix)
			}
		}
	}
	return conds, args
}

// storedEpisodesWhere selects stored, aired, non-adult episodes (e) whose
// series (t) passes the browse filter f.
func (c *Catalog) storedEpisodesWhere(f core.Filter) (string, []any, error) {
	show, childExclude := splitStoredFilter(f, core.KindEpisode)
	where, args, err := c.browseWhere(show)
	if err != nil {
		return "", nil, err
	}
	conds := []string{"e.type='episode'", "e.adult=0"}
	var outArgs []any
	if f.EpisodeShowKey != 0 {
		conds = append(conds, "e.show_key=?")
		outArgs = append(outArgs, f.EpisodeShowKey)
	}
	if f.EpisodeSeasonKey != 0 {
		conds = append(conds, "e.season=?")
		outArgs = append(outArgs, f.EpisodeSeasonKey.Season())
	}
	if source := arrLibrarySource(f); source != "" {
		conds = append(conds, c.arrStoredChildCondition("e", f, core.TypeEpisode))
		outArgs = append(outArgs, source)
	} else if cond, localArgs, ok := c.localStoredChildCondition("e", f, core.TypeEpisode); ok {
		conds = append(conds, cond)
		outArgs = append(outArgs, localArgs...)
	} else {
		conds = append(conds, c.orPlaybackPin("e", "(e.release_known=1 AND e.released_ts<=?)"))
		outArgs = append(outArgs, c.now().Unix())
	}
	cConds, cArgs := c.childFilterConds("e", f, childExclude)
	conds = append(conds, cConds...)
	outArgs = append(outArgs, cArgs...)
	visibility, visibilityArgs := c.childVisibilityConds(f.ChildVisibility)
	conds = append(conds, visibility...)
	outArgs = append(outArgs, visibilityArgs...)
	conds = append(conds, where)
	outArgs = append(outArgs, args...)
	if f.Group != nil {
		clause, a, err := c.compileBrowseGroup(f.Group, "e", core.KindEpisode, core.TypeShow)
		if err != nil {
			return "", nil, err
		}
		conds = append(conds, "("+clause+")")
		outArgs = append(outArgs, a...)
	}
	return strings.Join(conds, " AND "), outArgs, nil
}

// storedEpisodesProbeWhere selects stored, aired, non-adult episodes (e) and
// probes each episode's series (t) by primary key in a correlated EXISTS with
// OFFSET 0 so PostgreSQL and SQLite walk an episode index in order without
// hashing or scanning catalog_titles t.
func (c *Catalog) storedEpisodesProbeWhere(f core.Filter) (string, []any, error) {
	show, childExclude := splitStoredFilter(f, core.KindEpisode)
	where, args, err := c.browseWhere(show)
	if err != nil {
		return "", nil, err
	}
	conds := []string{"e.type='episode'", "e.adult=0"}
	var outArgs []any
	if f.EpisodeShowKey != 0 {
		conds = append(conds, "e.show_key=?")
		outArgs = append(outArgs, f.EpisodeShowKey)
	}
	if f.EpisodeSeasonKey != 0 {
		conds = append(conds, "e.season=?")
		outArgs = append(outArgs, f.EpisodeSeasonKey.Season())
	}
	if source := arrLibrarySource(f); source != "" {
		conds = append(conds, c.arrStoredChildCondition("e", f, core.TypeEpisode))
		outArgs = append(outArgs, source)
	} else if cond, localArgs, ok := c.localStoredChildCondition("e", f, core.TypeEpisode); ok {
		conds = append(conds, cond)
		outArgs = append(outArgs, localArgs...)
	} else {
		conds = append(conds, c.orPlaybackPin("e", "(e.release_known=1 AND e.released_ts<=?)"))
		outArgs = append(outArgs, c.now().Unix())
	}
	conds = append(conds, "e.show_key<>0")
	cConds, cArgs := c.childFilterConds("e", f, childExclude)
	conds = append(conds, cConds...)
	outArgs = append(outArgs, cArgs...)
	visibility, visibilityArgs := c.childVisibilityConds(f.ChildVisibility)
	showCond := "t.key=e.show_key AND " + where
	probeArgs := append([]any{}, args...)
	if len(visibility) > 0 {
		showCond += " AND " + strings.Join(visibility, " AND ")
		probeArgs = append(probeArgs, visibilityArgs...)
	}
	if f.Group != nil {
		clause, a, err := c.compileBrowseGroup(f.Group, "e", core.KindEpisode, core.TypeShow)
		if err != nil {
			return "", nil, err
		}
		showCond += " AND (" + clause + ")"
		probeArgs = append(probeArgs, a...)
	}
	conds = append(conds, "EXISTS(SELECT 1 FROM catalog_titles t WHERE "+showCond+" LIMIT 1 OFFSET 0)")
	outArgs = append(outArgs, probeArgs...)
	return strings.Join(conds, " AND "), outArgs, nil
}

// StoredEpisodesByKey returns up to limit stored, aired, non-adult episodes
// after the key after, in key order (series, season, episode), of the
// series the browse filter show admits. It reads the key range and probes
// each episode's series (or drives from admitted series when scoped), so a
// page costs the same however large the library; it refreshes nothing.
func (c *Catalog) StoredEpisodesByKey(ctx context.Context, show core.Filter, after core.RatingKey, limit int) ([]core.Title, error) {
	if show.IncludeKeys != nil && len(show.IncludeKeys) == 0 {
		return nil, nil
	}
	if err := c.ensureCatalogueSources(ctx, show); err != nil {
		return nil, err
	}
	show = c.viewerPaging(ctx, show)
	lo := max(int64(after), episodeKeyStart)
	if storedShowScoped(show) {
		where, args, err := c.storedEpisodesWhere(show)
		if err != nil {
			return nil, err
		}
		showLo, err := c.storedChildCursorShow(ctx, after)
		if err != nil {
			return nil, err
		}
		q := `SELECT ` + prefixedCols("e") + ` FROM catalog_titles t CROSS JOIN catalog_titles e WHERE t.key>=? AND t.key<? AND e.show_key=t.key AND e.key>? AND e.key<? AND (t.key>? OR e.key>?) AND ` + where + ` ORDER BY t.key ASC, e.key ASC LIMIT ?`
		return c.queryPagedTitles(ctx, q, append(append([]any{showLo, showKeyEnd, episodeKeyStart, c.storedEpisodeKeyEnd(), showLo, lo}, args...), limit)...)
	}
	where, args, err := c.storedEpisodesProbeWhere(show)
	if err != nil {
		return nil, err
	}
	q := `SELECT ` + prefixedCols("e") + ` FROM catalog_titles e WHERE e.key>? AND e.key<? AND ` + where + ` ORDER BY e.key LIMIT ?`
	return c.queryPagedTitles(ctx, q, append(append([]any{lo, c.storedEpisodeKeyEnd()}, args...), limit)...)
}

// CountStoredEpisodes counts StoredEpisodesByKey's whole set. Like a browse
// total, a large count is served from the last one while it recounts.
func (c *Catalog) CountStoredEpisodes(ctx context.Context, show core.Filter) (int, error) {
	if show.IncludeKeys != nil && len(show.IncludeKeys) == 0 {
		return 0, nil
	}
	if err := c.ensureCatalogueSources(ctx, show); err != nil {
		return 0, err
	}
	show = c.viewerPaging(ctx, show)
	if g := show.Group; g != nil {
		if uid, ok := episodeResumeViewer(g); ok {
			where, args, err := c.storedEpisodesWhere(show)
			if err != nil {
				return 0, err
			}
			var total int
			err = c.db.QueryRowContext(ctx, `SELECT COUNT(*)`+resumableEpisodesFrom+where, append([]any{uid}, args...)...).Scan(&total)
			return total, err
		}
		if watchedOnly(*g) {
			plain := show
			plain.Group = nil
			return c.CountPlayedEpisodes(ctx, plain, g.UserID, 0)
		}
		if unwatchedOnly(*g) {
			plain := show
			plain.Group = nil
			all, err := c.CountStoredEpisodes(ctx, plain)
			if err != nil {
				return 0, err
			}
			played, err := c.CountPlayedEpisodes(ctx, plain, g.UserID, 0)
			if err != nil {
				return 0, err
			}
			return max(all-played, 0), nil
		}
	}
	scoped := storedShowScoped(show)
	// When the rating histogram cannot answer a whole-library count,
	// evaluate the parent filter once per series with stored episodes.
	// Start at the partial index so an empty mirror skips all the shows.
	// Keep child-first when an indexed episode filter can narrow the scan.
	var seriesIndex, episodeIndex string
	if !scoped && show.IncludeKeys == nil && show.Group == nil && !c.histogramVisible(show.ChildVisibility) && !hasIndexedChildFilter(show) {
		seriesIndex = c.indexedBy("catalog_titles_episode_counts")
		episodeIndex = c.indexedBy("catalog_titles_show")
	}
	byParent := seriesIndex != "" && episodeIndex != ""
	var where string
	var args []any
	var err error
	if scoped || byParent {
		where, args, err = c.storedEpisodesWhere(show)
	} else {
		where, args, err = c.storedEpisodesProbeWhere(show)
	}
	if err != nil {
		return 0, err
	}
	uncacheable := c.storedBrowseUncacheable(show)
	ckey := "stored-episodes:" + browseFilterKey(c.policyKeyFilter(show)) + c.consoleGateKey(show)
	gen, minute := c.writeGen.Load(), c.minuteBucket()
	c.cacheMu.RLock()
	ent, ok := c.countCache[ckey]
	c.cacheMu.RUnlock()
	if uncacheable {
		ok = false
	}
	count := func(ctx context.Context) (int, error) {
		var total int
		var bySeries bool
		var err error
		total, bySeries, err = c.countStoredEpisodesBySeries(ctx, show)
		if err != nil {
			return 0, err
		}
		if !bySeries {
			if scoped {
				if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles t CROSS JOIN catalog_titles e WHERE t.key>? AND t.key<? AND e.show_key=t.key AND e.key>? AND e.key<? AND `+where,
					append([]any{showKeyStart, showKeyEnd, episodeKeyStart, c.storedEpisodeKeyEnd()}, args...)...).Scan(&total); err != nil {
					return 0, err
				}
			} else if byParent {
				// Look up each show by primary key. Choosing a secondary
				// index here can force a replan at every parameter bind.
				if err := c.db.QueryRowContext(ctx, store.SQLiteOnly+`SELECT COUNT(*) FROM
					(SELECT DISTINCT show_key FROM catalog_titles`+seriesIndex+`WHERE type='episode' AND adult=0 AND show_key<>0) s
					CROSS JOIN catalog_titles t NOT INDEXED CROSS JOIN catalog_titles e`+episodeIndex+`
					WHERE t.key=s.show_key AND e.show_key=t.key AND e.key>? AND e.key<? AND `+where,
					append([]any{episodeKeyStart, c.storedEpisodeKeyEnd()}, args...)...).Scan(&total); err != nil {
					return 0, err
				}
			} else {
				if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles e WHERE e.key>? AND e.key<? AND `+where,
					append([]any{episodeKeyStart, c.storedEpisodeKeyEnd()}, args...)...).Scan(&total); err != nil {
					return 0, err
				}
			}
		}
		if !uncacheable {
			c.cacheMu.Lock()
			if len(c.countCache) >= 1024 {
				c.countCache = map[string]cachedCount{}
			}
			c.countCache[ckey] = cachedCount{total: total, gen: gen, minute: minute, counted: time.Now()}
			c.cacheMu.Unlock()
		}
		return total, nil
	}
	switch {
	case ok && ent.gen == gen && ent.minute == minute:
		return ent.total, nil
	case ok && ent.total >= staleCountMin && !core.PublishedAvailability(ctx):
		// A busy catalogue bumps the write generation constantly; serving
		// the last large total while a recount runs behind the read keeps
		// a page's total from recounting the whole section (as
		// CountStoredSeasons does).
		if time.Since(ent.counted) >= recountEvery {
			_ = c.hydrate(ctx, "count:"+ckey, 0, func(ctx context.Context) error {
				_, err := count(ctx)
				return err
			})
		}
		return ent.total, nil
	}
	return count(ctx)
}

// EpisodesUnranked reports that no stored episode has a popularity, so a
// popularity order of episodes is their key order. TMDB gives episodes no
// popularity; this checks the index's two ends rather than assuming it.
func (c *Catalog) EpisodesUnranked(ctx context.Context) (bool, error) {
	// Separate MIN and MAX subqueries, so each is one index seek. After the
	// title index swap the index is the partial catalog_titles_child_pop;
	// SQLite uses a partial index only when the query repeats its WHERE
	// term (type='episode' alone does not imply the IN list). Without it
	// each subquery read every episode: 3 to 12 s on a 540k-title library.
	var ranked bool
	err := c.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT MIN(popularity) FROM catalog_titles WHERE type='episode' AND browsable=0 AND `+childPopPartial+`),0)<>0
		OR COALESCE((SELECT MAX(popularity) FROM catalog_titles WHERE type='episode' AND browsable=0 AND `+childPopPartial+`),0)<>0
		OR COALESCE((SELECT MIN(popularity) FROM catalog_titles WHERE type='episode' AND browsable=1 AND `+childPopPartial+`),0)<>0
		OR COALESCE((SELECT MAX(popularity) FROM catalog_titles WHERE type='episode' AND browsable=1 AND `+childPopPartial+`),0)<>0`).Scan(&ranked)
	return !ranked, err
}

// CanSearchStoredChildren reports whether stored child names are the names
// the viewer can see. An alternate layout can supply its own episode titles.
func (c *Catalog) CanSearchStoredChildren() bool {
	return !c.canProjectAlternateOrders()
}

// BrowseStoredEpisodes pages stored, aired episodes in the library without
// refreshing shows or seasons from TMDB. Sequential key-ordered pages advance
// via a cached key cursor so deep offsets stay O(limit).
func (c *Catalog) BrowseStoredEpisodes(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	if q.Filter.IncludeKeys != nil && len(q.Filter.IncludeKeys) == 0 {
		return emptyStoredChildPage(q), nil
	}
	if err := c.ensureCatalogueSources(ctx, q.Filter); err != nil {
		return core.Page{}, err
	}
	q.Filter = c.viewerPaging(ctx, q.Filter)
	q = useIndexedSort(q)
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	maxLimit := 1000
	if q.Sort == core.SortKey {
		maxLimit = 10000
	}
	limit = min(limit, maxLimit)
	offset := max(q.Offset, 0)
	gen, minBucket := c.writeGen.Load(), c.minuteBucket()
	uncacheable := c.storedBrowseUncacheable(q.Filter) || len(q.SortTerms) != 0
	ckey := "ep:" + browseFilterKey(c.policyKeyFilter(q.Filter)) + c.consoleGateKey(q.Filter)
	published := core.PublishedAvailability(ctx)
	bkey := fmt.Sprintf("%s|%s|%v|%v|%d|%d|%v|published:%v", ckey, q.Sort, q.Desc, q.SecondarySorts, offset, limit, q.NoTotal, published)
	if q.ListDisplayFacts {
		ctx = context.WithValue(ctx, listDisplayFactsKey{}, factsVisibility)
		bkey += "|list-display"
	}
	cursorPrefix := fmt.Sprintf("cursor:%s|%s|%v|%v|", ckey, q.Sort, q.Desc, q.SecondarySorts)
	ratingKeyOrder := !q.SortLastViewed && len(q.SecondarySorts) == 0 && q.Sort == core.SortKey
	keyOrder := !q.SortLastViewed && len(q.SecondarySorts) == 0 && (q.Sort == "" || (q.Sort == core.SortPopularity && !q.Desc))
	scope := core.BrowseScope(ctx)
	scopedWalk := scope != "" && keyOrder && !uncacheable
	var walkKey episodeWalkKey
	var afterKey core.RatingKey
	if scopedWalk {
		walkKey = storedEpisodeWalkKey(scope, q.Filter, offset)
		if offset > 0 {
			afterKey = c.episodeWalkAfter(walkKey)
			// A continuation can differ from an absolute offset after a
			// catalogue or availability change. Cache by its boundary too.
			bkey += "|walk-after:" + afterKey.String()
		}
	}

	c.cacheMu.Lock()
	if ent, ok := c.browseCache.Get(bkey); !uncacheable && !q.SortLastViewed && ok && ent.gen == gen && ent.minute == minBucket {
		c.cacheMu.Unlock()
		items := make([]core.Title, len(ent.page.Items))
		for i := range ent.page.Items {
			items[i] = cloneTitle(ent.page.Items[i])
		}
		if scopedWalk {
			c.rememberEpisodeWalk(walkKey, items)
		}
		return core.Page{Items: items, Total: ent.page.Total, TotalExact: ent.page.TotalExact}, nil
	}
	if offset > 0 && !scopedWalk && !uncacheable && !q.SortLastViewed {
		if cur, ok := c.browseCache.Get(cursorPrefix + strconv.Itoa(offset)); ok && pageCursorLive(cur, gen, minBucket) {
			afterKey = cur.page.Items[0].Key
		}
	}
	c.cacheMu.Unlock()

	var total int
	var err error
	if q.NoTotal {
		total = offset + limit
	} else {
		total, err = c.CountStoredEpisodes(ctx, q.Filter)
		if err != nil {
			return core.Page{}, err
		}
		if total == 0 || offset >= total {
			return core.Page{Items: []core.Title{}, Total: total, TotalExact: !q.NoTotal && published}, nil
		}
	}

	if len(q.SortTerms) != 0 {
		where, args, err := c.storedEpisodesWhere(q.Filter)
		if err != nil {
			return core.Page{}, err
		}
		items, err := c.browseSortTermPage(ctx, q, "e", "catalog_titles e"+c.arrIndexHint(q.Filter)+" JOIN catalog_titles t ON t.key=e.show_key", where, args, offset, limit)
		if q.NoTotal {
			total = offset + len(items)
		}
		return core.Page{Items: items, Total: total, TotalExact: !q.NoTotal && published}, err
	}
	if g := q.Filter.Group; q.SortLastViewed && len(q.SecondarySorts) == 0 && g != nil && g.UserID == q.SortViewerID && watchedOnly(*g) {
		plain := q.Filter
		plain.Group = nil
		items, err := c.PlayedEpisodesByLastViewed(ctx, plain, q.SortViewerID, 0, q.Desc, offset, limit)
		if q.NoTotal {
			total = offset + len(items)
		}
		return core.Page{Items: items, Total: total, TotalExact: !q.NoTotal && published}, err
	}
	resumeViewer, resumable := episodeResumeViewer(q.Filter.Group)
	if q.SortLastViewed && (!resumable || len(q.SecondarySorts) > 0 || resumeViewer != q.SortViewerID) {
		where, args, err := c.storedEpisodesWhere(q.Filter)
		if err != nil {
			return core.Page{}, err
		}
		items, err := c.browseHistoryPage(ctx, q, where, args, "e", offset, limit)
		if err != nil {
			return core.Page{}, err
		}
		if q.NoTotal {
			total = offset + len(items)
		}
		return core.Page{Items: items, Total: total, TotalExact: !q.NoTotal && published}, nil
	}
	if !q.SortLastViewed && !keyOrder && len(q.SecondarySorts) == 0 && q.Sort == core.SortPopularity {
		if unranked, err := c.EpisodesUnranked(ctx); err == nil && unranked {
			keyOrder = true
		}
	}

	smallScoped := q.Filter.EpisodeShowKey != 0 || storedShowScoped(q.Filter) && ((!q.NoTotal && total <= 5000) || q.Filter.CollectionMembers != 0 || hasRestrictedCatalogueSources(q.Filter.CatalogueSources))
	var items []core.Title
	switch {
	case ratingKeyOrder:
		where, args, werr := c.storedEpisodesProbeWhere(q.Filter)
		if werr != nil {
			return core.Page{}, werr
		}
		where += " AND e.key>? AND e.key<?"
		args = append(args, episodeKeyStart, c.storedEpisodeKeyEnd())
		items, err = c.storedRatingKeyPage(ctx, "e", where, args, q.Desc, afterKey, offset, limit)
	case resumable:
		where, args, werr := c.storedEpisodesWhere(q.Filter)
		if werr != nil {
			return core.Page{}, werr
		}
		order := storedChildOrder("e", q) + browseKeyOrder("e", q)
		if q.SortLastViewed {
			order = "w.last_viewed_at DESC, e.key ASC"
			if !q.Desc {
				order = "CASE WHEN w.last_viewed_at>0 THEN 0 ELSE 1 END, w.last_viewed_at ASC, e.key ASC"
			}
		}
		args = append(append([]any{resumeViewer}, args...), limit, offset)
		cols := prefixedCols("e")
		if q.SortLastViewed {
			cols += ", w.last_viewed_at"
		}
		query := `SELECT ` + cols + resumableEpisodesFrom + where + ` ORDER BY ` + order + ` LIMIT ? OFFSET ?`
		if q.SortLastViewed {
			items, err = c.queryHistoryTitles(ctx, true, query, args...)
		} else {
			items, err = c.queryPagedTitles(ctx, query, args...)
		}
	case q.Filter.Group != nil && watchedOnly(*q.Filter.Group):
		plain := q.Filter
		plain.Group = nil
		where, args, werr := c.playedEpisodesWhere(ctx, plain, 0)
		if werr != nil {
			return core.Page{}, werr
		}
		if q.Sort == core.SortUpdated && plain.UpdatedAfter == 0 {
			where = "e.fetched_at>=? AND " + where
			args = append([]any{int64(0)}, args...)
		}
		order := "e.key ASC"
		if !keyOrder {
			order = storedChildOrder("e", q) + browseKeyOrder("e", q)
		}
		sqlQ := `SELECT ` + prefixedCols("e") + c.playedEpisodesFrom() + where + ` ORDER BY ` + order + ` LIMIT ? OFFSET ?`
		a := append([]any{q.Filter.Group.UserID}, args...)
		a = append(a, limit, offset)
		items, err = c.queryPagedTitles(ctx, sqlQ, a...)
	case keyOrder && (offset == 0 || afterKey > 0):
		items, err = c.StoredEpisodesByKey(ctx, q.Filter, afterKey, limit)
	case keyOrder && storedShowScoped(q.Filter):
		where, args, werr := c.storedEpisodesWhere(q.Filter)
		if werr != nil {
			return core.Page{}, werr
		}
		sqlQ := `SELECT ` + prefixedCols("e") + ` FROM catalog_titles t CROSS JOIN catalog_titles e WHERE t.key>? AND t.key<? AND e.show_key=t.key AND e.key>? AND e.key<? AND ` + where + ` ORDER BY t.key ASC, e.key ASC LIMIT ? OFFSET ?`
		items, err = c.queryPagedTitles(ctx, sqlQ, append(append([]any{showKeyStart, showKeyEnd, episodeKeyStart, c.storedEpisodeKeyEnd()}, args...), limit, offset)...)
	case keyOrder:
		where, args, werr := c.storedEpisodesProbeWhere(q.Filter)
		if werr != nil {
			return core.Page{}, werr
		}
		sqlQ := `SELECT ` + prefixedCols("e") + ` FROM catalog_titles e WHERE e.key>? AND e.key<? AND ` + where + ` ORDER BY e.key ASC LIMIT ? OFFSET ?`
		items, err = c.queryPagedTitles(ctx, sqlQ, append(append([]any{episodeKeyStart, c.storedEpisodeKeyEnd()}, args...), limit, offset)...)
	case !smallScoped && q.Filter.IncludeKeys == nil && q.Sort == core.SortReleased:
		where, args, werr := c.storedEpisodesProbeWhere(q.Filter)
		if werr != nil {
			return core.Page{}, werr
		}
		release := q
		release.Filter.Type = core.TypeEpisode
		items, err = c.releasePage(ctx, release, "e", where, args, nil, offset, limit)
	case !smallScoped && q.Filter.IncludeKeys == nil && len(q.SecondarySorts) == 0 && (q.Sort == core.SortTitle || q.Sort == core.SortAdded || (q.Desc && q.Sort == core.SortUpdated)):
		where, args, werr := c.storedEpisodesProbeWhere(q.Filter)
		if werr != nil {
			return core.Page{}, werr
		}
		if q.Sort == core.SortUpdated && q.Filter.UpdatedAfter == 0 {
			where = "e.fetched_at>=? AND " + where
			args = append([]any{int64(0)}, args...)
		}
		order := storedChildOrder("e", q)
		sqlQ := `SELECT ` + prefixedCols("e") + ` FROM catalog_titles e` + c.episodeOrderIndex(q) + ` WHERE ` + where + ` ORDER BY ` + order + browseKeyOrder("e", q) + ` LIMIT ? OFFSET ?`
		items, err = c.queryPagedTitles(ctx, sqlQ, append(append([]any{}, args...), limit, offset)...)
	default:
		filter := q.Filter
		from := ` FROM catalog_titles e` + c.arrIndexHint(filter) + ` JOIN catalog_titles t ON t.key=e.show_key WHERE `
		var fromArgs []any
		if smallScoped {
			from, filter, fromArgs = c.storedEpisodePageScope(filter)
		}
		where, args, werr := c.storedEpisodesWhere(filter)
		if werr != nil {
			return core.Page{}, werr
		}
		if q.Sort == core.SortUpdated && q.Filter.UpdatedAfter == 0 {
			where = "e.fetched_at>=? AND " + where
			args = append([]any{int64(0)}, args...)
		}
		order := storedChildOrder("e", q)
		sqlQ := `SELECT ` + prefixedCols("e") + from + where + ` ORDER BY ` + order + browseKeyOrder("e", q) + ` LIMIT ? OFFSET ?`
		items, err = c.queryPagedTitles(ctx, sqlQ, append(append(fromArgs, args...), limit, offset)...)
	}
	if err != nil {
		return core.Page{}, err
	}
	if q.Sort == core.SortAdded {
		if err := c.applyAirAddedTimes(ctx, items, c.now()); err != nil {
			return core.Page{}, err
		}
	}
	if items == nil {
		items = []core.Title{}
	}
	if q.NoTotal {
		total = offset + len(items)
	}
	if !uncacheable && !q.SortLastViewed {
		c.cacheMu.Lock()
		if c.writeGen.Load() == gen {
			cachedItems := make([]core.Title, len(items))
			for i := range items {
				cachedItems[i] = cloneTitle(items[i])
			}
			c.browseCache.Add(bkey, cachedBrowse{page: core.Page{Items: cachedItems, Total: total, TotalExact: !q.NoTotal && published}, gen: gen, minute: minBucket})
		}
		// The cursor is stored even when a write landed during the read:
		// it only names where this sequential walk reached, and losing it
		// to background writes would break the chain on a busy catalogue.
		if !scopedWalk && (keyOrder || ratingKeyOrder) && len(items) > 0 {
			last := items[len(items)-1].Key
			c.browseCache.Add(cursorPrefix+strconv.Itoa(offset+len(items)), cachedBrowse{
				page: core.Page{Items: []core.Title{{Key: last}}}, gen: gen, minute: minBucket, at: time.Now(),
			})
		}
		c.cacheMu.Unlock()
	}
	if scopedWalk {
		c.rememberEpisodeWalk(walkKey, items)
	}
	return core.Page{Items: items, Total: total, TotalExact: !q.NoTotal && published}, nil
}

func (c *Catalog) storedEpisodePageScope(f core.Filter) (from string, scope core.Filter, args []any) {
	shows, scope, args := c.collectionBrowseScope(f)
	if len(args) != 0 {
		from = ` FROM ` + shows + ` CROSS JOIN LATERAL
			(SELECT * FROM catalog_titles WHERE show_key=t.key AND key>? AND key<? OFFSET 0) e
			WHERE t.key>? AND t.key<? AND `
		return from, scope, append(args, episodeKeyStart, c.storedEpisodeKeyEnd(), showKeyStart, showKeyEnd)
	}
	from = ` FROM catalog_titles t CROSS JOIN catalog_titles e WHERE t.key>? AND t.key<? AND e.show_key=t.key AND e.key>? AND e.key<? AND `
	return from, scope, []any{showKeyStart, showKeyEnd, episodeKeyStart, c.storedEpisodeKeyEnd()}
}

// episodeOrderIndex keeps SQLite on the requested order even when a
// release or parent predicate would otherwise make it pick a full sort.
func (c *Catalog) episodeOrderIndex(q core.BrowseQuery) string {
	if hint := c.arrIndexHint(q.Filter); hint != "" {
		return hint
	}
	suffix := "_asc"
	if q.Desc {
		suffix = "_desc"
	}
	switch q.Sort {
	case core.SortTitle:
		return c.indexedBy("catalog_titles_episode_name" + suffix)
	case core.SortAdded:
		return c.indexedBy("catalog_titles_episode_date" + suffix)
	default:
		return ""
	}
}

const resumableEpisodesFrom = ` FROM state_watch w CROSS JOIN catalog_titles e CROSS JOIN catalog_titles t
 WHERE w.user_id=? AND w.view_offset_ns>0 AND e.key=w.rating_key AND t.key=e.show_key AND `

// Find the positive resume predicate in the conjunction built for an Items
// listing. Driving from that viewer's resume rows also bounds the count.
func episodeResumeViewer(g *core.FilterGroup) (int64, bool) {
	if g == nil {
		return 0, false
	}
	if g.InProgress != nil && *g.InProgress && g.UserID > 0 && !g.ParentOnly && (g.Scope == "" || g.Scope == core.TypeEpisode) {
		return g.UserID, true
	}
	if g.Operator == "and" && !g.ParentOnly && (g.Scope == "" || g.Scope == core.TypeEpisode) {
		for i := range g.Children {
			if uid, ok := episodeResumeViewer(&g.Children[i]); ok {
				return uid, true
			}
		}
	}
	return 0, false
}

func storedChildOrder(alias string, q core.BrowseQuery) string {
	col := alias + ".key"
	switch q.Sort {
	case core.SortEpisodeSequence:
		return alias + ".season ASC, " + alias + ".episode ASC"
	case core.SortTitle:
		col = alias + ".sort_title"
	case core.SortReleased:
		return core.ReleaseDateOrderSQL(alias+".released_ts", q.Desc) + browseSecondaryOrder(alias, q.Filter.Type, q.SecondarySorts)
	case core.SortAdded:
		col = alias + ".released_ts"
	case core.SortYear:
		col = alias + ".year"
	case core.SortRating:
		col = alias + ".rating"
	case core.SortDuration:
		col = alias + ".runtime_sec"
	case core.SortUpdated:
		col = alias + ".fetched_at"
	case core.SortPopularity:
		col = alias + ".popularity"
	}
	dir := "ASC"
	if q.Desc {
		dir = "DESC"
	}
	return col + " " + dir + browseSecondaryOrder(alias, q.Filter.Type, q.SecondarySorts)
}

func (c *Catalog) storedRatingKeyPage(ctx context.Context, alias, where string, args []any, desc bool, after core.RatingKey, offset, limit int) ([]core.Title, error) {
	from := "catalog_titles " + alias + c.ratingKeyPageHint()
	if after != 0 {
		op := ">"
		if desc {
			op = "<"
		}
		where += " AND " + alias + ".key" + op + "?"
		args = append(args, after)
		offset = 0
	}
	return c.queryPagedTitles(ctx, c.ratingKeyPageSQL(alias, from, where, desc), append(args, limit, offset)...)
}

// storedSeasonsWhere selects stored, non-adult seasons (s) whose series (t)
// passes the browse filter f. The public catalogue uses the shared season
// projection for listability. Owned libraries use their source membership.
func (c *Catalog) storedSeasonsWhere(f core.Filter, probeParent bool) (string, []any, error) {
	show, childExclude := splitStoredFilter(f, core.KindSeason)
	where, args, err := c.browseWhere(show)
	if err != nil {
		return "", nil, err
	}
	var conds []string
	var outArgs []any
	if source := arrLibrarySource(f); source != "" {
		conds = []string{"s.type='season'", "s.adult=0", c.arrStoredChildCondition("s", f, core.TypeSeason)}
		outArgs = []any{source}
	} else if cond, localArgs, ok := c.localStoredChildCondition("s", f, core.TypeSeason); ok {
		conds = []string{"s.type='season'", "s.adult=0", cond}
		outArgs = localArgs
	} else {
		conds = []string{"s.type='season'", "s.adult=0", "(" + c.seasonDates("s", c.now().Unix()).listable + ")"}
	}
	conds = append(conds, fmt.Sprintf("s.key>%d AND s.key<%d", seasonKeyStart, seasonKeyEnd))
	cConds, cArgs := c.childFilterConds("s", f, childExclude)
	conds = append(conds, cConds...)
	outArgs = append(outArgs, cArgs...)
	if f.Group != nil {
		clause, a, err := c.compileBrowseGroup(f.Group, "s", core.KindSeason, core.TypeShow)
		if err != nil {
			return "", nil, err
		}
		where += " AND (" + clause + ")"
		args = append(args, a...)
	}
	if probeParent {
		where = "EXISTS(SELECT 1 FROM catalog_titles t WHERE t.key=s.show_key AND " + where + " LIMIT 1 OFFSET 0)"
	}
	return strings.Join(append(conds, where), " AND "), append(outArgs, args...), nil
}

// StoredSeasonsByKey returns up to limit stored, listable seasons after the
// key after, in key order (series, season), of the series the browse filter
// show admits. It never refreshes shows or seasons from TMDB.
func (c *Catalog) StoredSeasonsByKey(ctx context.Context, show core.Filter, after core.RatingKey, limit int) ([]core.Title, error) {
	if show.IncludeKeys != nil && len(show.IncludeKeys) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		return []core.Title{}, nil
	}
	if err := c.ensureCatalogueSources(ctx, show); err != nil {
		return nil, err
	}
	show = c.viewerPaging(ctx, show)
	where, args, err := c.storedSeasonsWhere(show, false)
	if err != nil {
		return nil, err
	}
	lo := max(int64(after), seasonKeyStart)
	scoped := storedShowScoped(show)
	q := `SELECT ` + prefixedCols("s") + ` FROM catalog_titles s JOIN catalog_titles t ON t.key=s.show_key WHERE s.key>? AND s.key<? AND ` + where + ` ORDER BY s.key ASC LIMIT ?`
	if scoped {
		q = `SELECT ` + prefixedCols("s") + ` FROM catalog_titles t CROSS JOIN catalog_titles s WHERE t.key>=? AND t.key<? AND s.show_key=t.key AND s.key>? AND s.key<? AND (t.key>? OR s.key>?) AND ` + where + ` ORDER BY t.key ASC, s.key ASC LIMIT ?`
	}
	if !scoped {
		return c.queryPagedTitles(ctx, q, append(append([]any{lo, seasonKeyEnd}, args...), limit)...)
	}
	showLo, err := c.storedChildCursorShow(ctx, after)
	if err != nil {
		return nil, err
	}
	return c.queryPagedTitles(ctx, q, append(append([]any{showLo, showKeyEnd, seasonKeyStart, seasonKeyEnd, showLo, lo}, args...), limit)...)
}

// CountStoredSeasons counts the stored, listable seasons in the library for
// the browse filter show.
func (c *Catalog) CountStoredSeasons(ctx context.Context, show core.Filter) (int, error) {
	if show.IncludeKeys != nil && len(show.IncludeKeys) == 0 {
		return 0, nil
	}
	if err := c.ensureCatalogueSources(ctx, show); err != nil {
		return 0, err
	}
	show = c.viewerPaging(ctx, show)
	if g := show.Group; g != nil {
		if watchedOnly(*g) {
			plain := show
			plain.Group = nil
			return c.countPlayedSeasons(ctx, plain, g.UserID)
		}
		if unwatchedOnly(*g) {
			plain := show
			plain.Group = nil
			all, err := c.CountStoredSeasons(ctx, plain)
			if err != nil {
				return 0, err
			}
			played, err := c.countPlayedSeasons(ctx, plain, g.UserID)
			if err != nil {
				return 0, err
			}
			return max(all-played, 0), nil
		}
	}
	where, args, err := c.storedSeasonsWhere(show, false)
	if err != nil {
		return 0, err
	}
	scoped := storedShowScoped(show)
	uncacheable := show.Group != nil || c.storedBrowseUncacheable(show)
	ckey := "stored-seasons:" + browseFilterKey(c.policyKeyFilter(show)) + c.consoleGateKey(show)
	gen, minute := c.writeGen.Load(), c.minuteBucket()
	c.cacheMu.RLock()
	ent, ok := c.countCache[ckey]
	c.cacheMu.RUnlock()
	if uncacheable {
		ok = false
	}
	count := func(ctx context.Context) (int, error) {
		var total int
		if scoped {
			if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles t CROSS JOIN catalog_titles s WHERE t.key>? AND t.key<? AND s.show_key=t.key AND s.key>? AND s.key<? AND `+where,
				append([]any{showKeyStart, showKeyEnd, seasonKeyStart, seasonKeyEnd}, args...)...).Scan(&total); err != nil {
				return 0, err
			}
		} else {
			if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles s JOIN catalog_titles t ON t.key=s.show_key WHERE s.key>? AND s.key<? AND `+where,
				append([]any{seasonKeyStart, seasonKeyEnd}, args...)...).Scan(&total); err != nil {
				return 0, err
			}
		}
		if !uncacheable {
			c.cacheMu.Lock()
			if len(c.countCache) >= 1024 {
				c.countCache = map[string]cachedCount{}
			}
			c.countCache[ckey] = cachedCount{total: total, gen: gen, minute: minute, counted: time.Now()}
			c.cacheMu.Unlock()
		}
		return total, nil
	}
	switch {
	case ok && ent.gen == gen && ent.minute == minute:
		return ent.total, nil
	case ok && ent.total >= staleCountMin:
		if time.Since(ent.counted) >= recountEvery {
			_ = c.hydrate(ctx, "count:"+ckey, 0, func(ctx context.Context) error {
				_, err := count(ctx)
				return err
			})
		}
		return ent.total, nil
	}
	return count(ctx)
}

func (c *Catalog) countPlayedSeasons(ctx context.Context, show core.Filter, userID int64) (int, error) {
	where, args, err := c.storedSeasonsWhere(show, false)
	if err != nil {
		return 0, err
	}
	wSQL, wArgs := c.watchedSeasonKeysSQL(userID)
	a := append(append([]any{}, wArgs...), args...)
	var total int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles s JOIN catalog_titles t ON t.key=s.show_key WHERE s.key IN (`+wSQL+`) AND `+where, a...).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

// BrowseStoredSeasons pages stored, listable seasons in the library without
// refreshing shows or seasons from TMDB.
func (c *Catalog) BrowseStoredSeasons(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	if q.Filter.IncludeKeys != nil && len(q.Filter.IncludeKeys) == 0 {
		return emptyStoredChildPage(q), nil
	}
	if err := c.ensureCatalogueSources(ctx, q.Filter); err != nil {
		return core.Page{}, err
	}
	q.Filter = c.viewerPaging(ctx, q.Filter)
	if len(q.SortTerms) == 0 && !q.SortLastViewed && (q.Sort == core.SortAdded || q.Sort == core.SortReleased) {
		q.SortTerms = []core.BrowseSortTerm{{Sort: q.Sort, Desc: q.Desc, MissingLast: q.Sort == core.SortReleased}}
		for _, term := range q.SecondarySorts {
			q.SortTerms = append(q.SortTerms, core.BrowseSortTerm{Sort: term.Sort, Desc: term.Desc})
		}
	}
	q = useIndexedSort(q)
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	maxLimit := 1000
	if q.Sort == core.SortKey {
		maxLimit = 10000
	}
	limit = min(limit, maxLimit)
	offset := max(q.Offset, 0)
	gen, minBucket := c.writeGen.Load(), c.minuteBucket()
	cacheable := q.Filter.Group == nil && !c.storedBrowseUncacheable(q.Filter) && len(q.SortTerms) == 0
	ckey := "sn:" + browseFilterKey(c.policyKeyFilter(q.Filter)) + c.consoleGateKey(q.Filter)
	bkey := fmt.Sprintf("%s|%s|%v|%v|%d|%d|%v", ckey, q.Sort, q.Desc, q.SecondarySorts, offset, limit, q.NoTotal)
	cursorPrefix := fmt.Sprintf("cursor:%s|%s|%v|%v|", ckey, q.Sort, q.Desc, q.SecondarySorts)

	c.cacheMu.Lock()
	if ent, ok := c.browseCache.Get(bkey); cacheable && !q.SortLastViewed && ok && ent.gen == gen && ent.minute == minBucket {
		c.cacheMu.Unlock()
		items := make([]core.Title, len(ent.page.Items))
		for i := range ent.page.Items {
			items[i] = cloneTitle(ent.page.Items[i])
		}
		return core.Page{Items: items, Total: ent.page.Total}, nil
	}
	var afterKey core.RatingKey
	if offset > 0 && cacheable && !q.SortLastViewed {
		if cur, ok := c.browseCache.Get(cursorPrefix + strconv.Itoa(offset)); ok && pageCursorLive(cur, gen, minBucket) {
			afterKey = cur.page.Items[0].Key
		}
	}
	c.cacheMu.Unlock()

	var total int
	var err error
	if q.NoTotal {
		total = offset + limit
	} else {
		total, err = c.CountStoredSeasons(ctx, q.Filter)
		if err != nil {
			return core.Page{}, err
		}
		if !q.SortLastViewed && (total == 0 || offset >= total) {
			return core.Page{Items: []core.Title{}, Total: total}, nil
		}
	}

	if len(q.SortTerms) != 0 {
		where, args, err := c.storedSeasonsWhere(q.Filter, false)
		if err != nil {
			return core.Page{}, err
		}
		items, err := c.browseSortTermPage(ctx, q, "s", "catalog_titles s"+c.arrIndexHint(q.Filter)+" JOIN catalog_titles t ON t.key=s.show_key", where, args, offset, limit)
		if q.NoTotal {
			total = offset + len(items)
		}
		return core.Page{Items: items, Total: total}, err
	}
	if q.SortLastViewed {
		where, args, err := c.storedSeasonsWhere(q.Filter, false)
		if err != nil {
			return core.Page{}, err
		}
		items, err := c.browseHistoryPage(ctx, q, where, args, "s", offset, limit)
		if err != nil {
			return core.Page{}, err
		}
		if q.NoTotal {
			total = offset + len(items)
		}
		return core.Page{Items: items, Total: total}, nil
	}

	ratingKeyOrder := !q.SortLastViewed && len(q.SecondarySorts) == 0 && q.Sort == core.SortKey
	keyOrder := !q.SortLastViewed && len(q.SecondarySorts) == 0 && (q.Sort == "" || (q.Sort == core.SortPopularity && !q.Desc))
	var items []core.Title
	switch {
	case ratingKeyOrder:
		where, args, werr := c.storedSeasonsWhere(q.Filter, true)
		if werr != nil {
			return core.Page{}, werr
		}
		items, err = c.storedRatingKeyPage(ctx, "s", where, args, q.Desc, afterKey, offset, limit)
	case q.Filter.Group != nil && watchedOnly(*q.Filter.Group):
		plain := q.Filter
		plain.Group = nil
		where, args, werr := c.storedSeasonsWhere(plain, false)
		if werr != nil {
			return core.Page{}, werr
		}
		if q.Sort == core.SortUpdated && plain.UpdatedAfter == 0 {
			where = "s.fetched_at>=? AND " + where
			args = append([]any{int64(0)}, args...)
		}
		order := "s.key ASC"
		if !keyOrder {
			order = storedChildOrder("s", q) + browseKeyOrder("s", q)
		}
		wSQL, wArgs := c.watchedSeasonKeysSQL(q.Filter.Group.UserID)
		sqlQ := `SELECT ` + prefixedCols("s") + ` FROM catalog_titles s JOIN catalog_titles t ON t.key=s.show_key WHERE s.key IN (` + wSQL + `) AND ` + where + ` ORDER BY ` + order + ` LIMIT ? OFFSET ?`
		a := append(append([]any{}, wArgs...), args...)
		a = append(a, limit, offset)
		items, err = c.queryPagedTitles(ctx, sqlQ, a...)
	case keyOrder && (offset == 0 || afterKey > 0):
		items, err = c.StoredSeasonsByKey(ctx, q.Filter, afterKey, limit)
	case keyOrder && total <= 500:
		all, aerr := c.StoredSeasonsByKey(ctx, q.Filter, 0, offset+limit)
		if aerr != nil {
			return core.Page{}, aerr
		}
		if offset < len(all) {
			items = all[offset:min(offset+limit, len(all))]
		}
	case keyOrder && storedShowScoped(q.Filter):
		where, args, werr := c.storedSeasonsWhere(q.Filter, false)
		if werr != nil {
			return core.Page{}, werr
		}
		sqlQ := `SELECT ` + prefixedCols("s") + ` FROM catalog_titles t CROSS JOIN catalog_titles s WHERE t.key>? AND t.key<? AND s.show_key=t.key AND s.key>? AND s.key<? AND ` + where + ` ORDER BY t.key ASC, s.key ASC LIMIT ? OFFSET ?`
		items, err = c.queryPagedTitles(ctx, sqlQ, append(append([]any{showKeyStart, showKeyEnd, seasonKeyStart, seasonKeyEnd}, args...), limit, offset)...)
	case keyOrder:
		where, args, werr := c.storedSeasonsWhere(q.Filter, false)
		if werr != nil {
			return core.Page{}, werr
		}
		sqlQ := `SELECT ` + prefixedCols("s") + ` FROM catalog_titles s JOIN catalog_titles t ON t.key=s.show_key WHERE s.key>? AND s.key<? AND ` + where + ` ORDER BY s.key ASC LIMIT ? OFFSET ?`
		items, err = c.queryPagedTitles(ctx, sqlQ, append(append([]any{seasonKeyStart, seasonKeyEnd}, args...), limit, offset)...)
	default:
		where, args, werr := c.storedSeasonsWhere(q.Filter, false)
		if werr != nil {
			return core.Page{}, werr
		}
		if q.Sort == core.SortUpdated && q.Filter.UpdatedAfter == 0 {
			where = "s.fetched_at>=? AND " + where
			args = append([]any{int64(0)}, args...)
		}
		order := storedChildOrder("s", q)
		sqlQ := `SELECT ` + prefixedCols("s") + ` FROM catalog_titles s` + c.arrIndexHint(q.Filter) + ` JOIN catalog_titles t ON t.key=s.show_key WHERE ` + where + ` ORDER BY ` + order + browseKeyOrder("s", q) + ` LIMIT ? OFFSET ?`
		items, err = c.queryPagedTitles(ctx, sqlQ, append(append([]any{}, args...), limit, offset)...)
	}
	if err != nil {
		return core.Page{}, err
	}
	if items == nil {
		items = []core.Title{}
	}
	if q.NoTotal {
		total = offset + len(items)
	}
	if cacheable && !q.SortLastViewed {
		c.cacheMu.Lock()
		if c.writeGen.Load() == gen {
			cachedItems := make([]core.Title, len(items))
			for i := range items {
				cachedItems[i] = cloneTitle(items[i])
			}
			c.browseCache.Add(bkey, cachedBrowse{page: core.Page{Items: cachedItems, Total: total}, gen: gen, minute: minBucket})
		}
		if (keyOrder || ratingKeyOrder) && len(items) > 0 {
			last := items[len(items)-1].Key
			c.browseCache.Add(cursorPrefix+strconv.Itoa(offset+len(items)), cachedBrowse{
				page: core.Page{Items: []core.Title{{Key: last}}}, gen: gen, minute: minBucket, at: time.Now(),
			})
		}
		c.cacheMu.Unlock()
	}
	return core.Page{Items: items, Total: total}, nil
}
