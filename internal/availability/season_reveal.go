package availability

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	seasonRevealCooldown  = 6 * time.Hour
	seasonRevealHourlyMax = 20
	seasonRevealMaxChecks = 12
	// seasonRevealEpisodeSearches bounds per-episode lookups after the season
	// search, for sources that return only packs to a season search.
	seasonRevealEpisodeSearches = 4
	seasonRevealTimeout         = 25 * time.Second
)

func init() {
	store.RegisterAfter("availability_season_reveal", "availability")
	store.Register("availability_season_reveal", 1, `CREATE TABLE availability_season_reveal(season_key INTEGER PRIMARY KEY, checked_at INTEGER NOT NULL);`)
	store.RegisterDialect("availability_season_reveal", 1, store.Postgres, `CREATE TABLE availability_season_reveal(season_key BIGINT PRIMARY KEY, checked_at BIGINT NOT NULL);`)
	// A season a viewer opened or played is followed (engaged_at) and keeps
	// its next scheduled look (next_at, season_revisit.go).
	store.Register("availability_season_reveal", 2, `
ALTER TABLE availability_season_reveal ADD COLUMN engaged_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE availability_season_reveal ADD COLUMN next_at INTEGER NOT NULL DEFAULT 0;`)
	store.RegisterDialect("availability_season_reveal", 2, store.Postgres, `
ALTER TABLE availability_season_reveal ADD COLUMN engaged_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE availability_season_reveal ADD COLUMN next_at BIGINT NOT NULL DEFAULT 0;`)
	store.Register("availability_season_reveal", 3, `
CREATE INDEX availability_season_reveal_next ON availability_season_reveal(next_at) WHERE next_at>0;
CREATE INDEX availability_season_reveal_checked ON availability_season_reveal(checked_at) WHERE checked_at>0;`)
	// Seasons searched within the follow window before then count as
	// followed from that search, with a look due once its cooldown ends.
	store.Register("availability_season_reveal", 4, "")
	store.RegisterSQLiteChunks("availability_season_reveal", 4, followSearchedSeasons)
	store.RegisterPostgresChunks("availability_season_reveal", 4, followSearchedSeasons)
}

// SeasonRevealsIdle covers both the initial title lookup and the cached
// season check it can start. Scheduled follow-ups are separate work.
func (s *Service) SeasonRevealsIdle() <-chan struct{} { return s.seasonRevealWork.Idle() }

// RevealTitleSeason resolves a show, season, or episode key to its regular
// season and looks for already-discovered evidence off the request path.
func (s *Service) RevealTitleSeason(key core.RatingKey) {
	if s == nil || s.d.Search == nil || key == 0 {
		return
	}
	ctx := core.WithCachedIndexerSearch(core.WithUnattendedSearch(s.bgCtx))
	switch key.Kind() {
	case core.KindSeason:
		s.startSeasonReveal(ctx, key, true)
	case core.KindEpisode, core.KindShow:
		s.visibilityMu.Lock()
		if s.closed || s.bgCtx.Err() != nil {
			s.visibilityMu.Unlock()
			return
		}
		s.bg.Add(1)
		s.seasonRevealWork.Add()
		s.visibilityMu.Unlock()
		go func() {
			defer s.bg.Done()
			defer s.seasonRevealWork.Done()
			var seasonKey core.RatingKey
			if key.Kind() == core.KindShow {
				seasonKey = s.latestStartedSeason(s.bgCtx, key)
			} else if title, err := s.d.Catalog.CachedTitle(s.bgCtx, key); err == nil && title != nil {
				seasonKey = releaseSeasonKey(title)
			}
			if seasonKey != 0 {
				s.startSeasonReveal(ctx, seasonKey, false)
			}
		}()
	}
}

// releaseSeasonKey resolves an episode's regular effective season container.
func releaseSeasonKey(t *core.Title) core.RatingKey {
	if t.Type != core.TypeEpisode || t.Season <= 0 {
		return 0
	}
	if t.ParentKey != 0 {
		return t.ParentKey
	}
	return t.Key.Parent()
}

// RevealSeason looks for retained episode evidence off the request path.
func (s *Service) RevealSeason(_ context.Context, seasonKey core.RatingKey) {
	if s == nil || s.d.Search == nil {
		return
	}
	if seasonKey.Kind() != core.KindSeason {
		return
	}
	s.startSeasonReveal(core.WithCachedIndexerSearch(core.WithUnattendedSearch(s.bgCtx)), seasonKey, true)
}

func (s *Service) startSeasonReveal(ctx context.Context, seasonKey core.RatingKey, async bool) {
	now := s.now()
	s.revealMu.Lock()
	if s.revealInFlight == nil {
		s.revealInFlight = map[core.RatingKey]bool{}
	}
	if s.revealChecked == nil {
		s.revealChecked = map[core.RatingKey]time.Time{}
	}
	if s.revealInFlight[seasonKey] {
		s.revealMu.Unlock()
		return
	}
	if last := s.revealChecked[seasonKey]; !last.IsZero() && now.Sub(last) < seasonRevealCooldown {
		s.revealMu.Unlock()
		return
	}
	s.revealInFlight[seasonKey] = true
	s.revealMu.Unlock()

	finish := func() {
		s.revealMu.Lock()
		delete(s.revealInFlight, seasonKey)
		s.revealMu.Unlock()
	}

	if !async {
		defer finish()
		s.runRevealSeason(ctx, seasonKey, revealViewer)
		return
	}

	s.visibilityMu.Lock()
	if s.closed || s.bgCtx.Err() != nil {
		s.visibilityMu.Unlock()
		finish()
		return
	}
	s.bg.Add(1)
	s.seasonRevealWork.Add()
	s.visibilityMu.Unlock()

	go func() {
		defer s.bg.Done()
		defer s.seasonRevealWork.Done()
		defer finish()
		s.runRevealSeason(ctx, seasonKey, revealViewer)
	}()
}

// revealMode says who started a season reveal.
type revealMode int

const (
	// revealViewer: a viewer opened or played the season. It reuses cached
	// search answers only, and marks the season followed.
	revealViewer revealMode = iota
	// revealFollowUp: a followed season's scheduled look after an episode
	// aired (season_revisit.go). Its season search goes out live within the
	// background allowance, and only when an aired episode is still hidden.
	revealFollowUp
)

func (s *Service) runRevealSeason(ctx context.Context, seasonKey core.RatingKey, mode revealMode) {
	if ctx.Err() != nil {
		return
	}
	now := s.now()
	episodes, err := s.seasonEpisodes(ctx, seasonKey)
	if err != nil {
		return
	}
	follow := seasonFollowUp{season: seasonKey, mode: mode, at: now, searchFrom: now}
	defer func() { s.scheduleSeasonFollowUp(ctx, &follow) }()
	if len(episodes) == 0 {
		return
	}
	playable := s.playableEpisodeReleases(ctx, episodes)
	episodeKeys := make([]core.RatingKey, len(episodes))
	for i, ep := range episodes {
		episodeKeys[i] = ep.Key
	}
	found := s.gateKeys(ctx, "closed=0 AND ", nil, episodeKeys)
	detector, _ := s.d.Validator.(interface{ EpisodeDateIdentified(*core.Title) bool })
	input := s.discoverySnapshot()
	today := now.UTC().Truncate(24 * time.Hour)
	releasedCount := 0
	var unreleased []core.Title
	for _, ep := range episodes {
		if ep.Adult || ep.Season <= 0 || ep.Episode <= 0 {
			continue
		}
		released := s.episodeReleased(ep, now, playable)
		if found[ep.Key] || released {
			releasedCount++
		}
		// Today's air date can already have passed while the playable gate
		// is still waiting for a release. Reuse this season's cached check.
		waitingForBroadcast := released && !cmp.Or(ep.EpisodeAirDate, ep.Released).Before(today) &&
			input.needsEvidence(ep) && detector != nil && detector.EpisodeDateIdentified(&ep)
		// An aired episode the playable gate still hides needs the same
		// lookup: feeds can miss it when their daily page allowance runs out.
		if !found[ep.Key] && (!released || waitingForBroadcast || airedHidden(ep, now, input)) {
			follow.wait(ep, input)
			if mode == revealViewer || follow.due(ep.Key) {
				unreleased = append(unreleased, ep)
			}
		}
	}
	if mode == revealFollowUp && len(unreleased) == 0 {
		// Only an aired episode the feeds have not shown is worth a live
		// search. A future one is looked for once it airs.
		return
	}
	if releasedCount == 0 || len(unreleased) == 0 {
		if releasedCount > 0 && len(unreleased) == 0 {
			// Completed seasons cannot gain unreleased episodes until metadata changes;
			// memoize in memory without spending the hourly server-wide search cap.
			s.revealMu.Lock()
			s.revealChecked[seasonKey] = now
			s.revealMu.Unlock()
		}
		return
	}
	claimed, retry := s.claimSeasonRevealSlot(ctx, seasonKey, now)
	follow.searchFrom = retry
	if !claimed {
		return
	}

	sample := unreleased[0]
	showKey := sample.ShowKey
	if showKey == 0 {
		showKey = seasonKey.Parent()
	}
	var show *core.Title
	if got, e := s.d.Catalog.CachedTitle(ctx, showKey); e == nil && got != nil {
		show = got
	}
	for i := range unreleased {
		ep := &unreleased[i]
		if ep.ShowKey == 0 {
			ep.ShowKey = showKey
		}
		if show != nil {
			ep.ShowIDs = show.IDs
			if ep.ShowTitle == "" {
				ep.ShowTitle = show.Title
			}
			if ep.ShowOriginalTitle == "" {
				ep.ShowOriginalTitle = show.OriginalTitle
			}
			if ep.ShowYear == 0 {
				ep.ShowYear = show.Year
			}
			if ep.ShowEpisodeCount == 0 && show.LeafCount > 0 {
				ep.ShowEpisodeCount = show.LeafCount
			}
			if ep.Language == "" {
				ep.Language = show.Language
			}
			if len(ep.AlternativeTitles) == 0 {
				ep.AlternativeTitles = show.AlternativeTitles
			}
		}
	}

	sample = unreleased[0]
	req := core.SearchRequest{
		Type:              core.TypeEpisode,
		EpisodeSource:     sample.EpisodeOrder.Source,
		IDs:               sample.ShowIDs,
		Title:             cmp.Or(sample.ShowTitle, sample.Title),
		OriginalTitle:     sample.ShowOriginalTitle,
		Year:              cmp.Or(sample.ShowYear, sample.Year),
		AlternativeTitles: sample.AlternativeTitles,
		Season:            sample.Season,
	}
	if show != nil {
		req.IDs = show.IDs
		req.Title = show.Title
		req.OriginalTitle = show.OriginalTitle
		req.Year = show.Year
		req.AlternativeTitles = show.AlternativeTitles
	}
	if req.Title == "" && len(req.IDs.IMDB) == 0 && req.IDs.TMDB == 0 && req.IDs.TVDB == 0 {
		return
	}

	_, cfg := s.discoverySnap()
	live := s.budgets()
	rctx := core.WithoutOnDemandStreams(
		core.WithUnattendedSearch(
			core.WithIndexerPurpose(
				core.WithForegroundReserve(ctx, live.ReservePercent),
				core.IndexerPurposeWarmup,
			),
		),
	)
	sctx := rctx
	seasonCtx := func(ctx context.Context) context.Context { return ctx }
	verifyContext := func(ctx context.Context) context.Context { return ctx }
	if mode == revealFollowUp {
		// One live season search, admitted request by request through each
		// indexer's daily background allowance after its reserved head polls.
		seasonCtx = func(ctx context.Context) context.Context {
			return core.WithoutOnDemandStreams(core.WithAdmittedBackgroundSearch(s.budgetContext(ctx, titleSearch)))
		}
		// A newly discovered NZB needs the normal metered availability
		// verification path. A viewer warmup can only read a kept NZB.
		verifyContext = func(ctx context.Context) context.Context { return s.budgetContext(ctx, verifyCheck) }
	}
	if len(cfg.IndexerIDs) > 0 && s.d.Feeds != nil {
		sources := s.feedSources()
		if len(sources) > 0 {
			skip := make(map[string]bool, len(sources))
			for _, f := range sources {
				if !selected(cfg.IndexerIDs, f.ID) {
					skip[f.ID] = true
				}
			}
			if len(skip) > 0 {
				sctx = core.WithIndexerSkip(rctx, skip)
				base := seasonCtx
				seasonCtx = func(ctx context.Context) context.Context { return core.WithIndexerSkip(base(ctx), skip) }
			}
		}
	}

	candidatesByKey := make(map[core.RatingKey]*core.Title, len(unreleased))
	for i := range unreleased {
		candidatesByKey[unreleased[i].Key] = &unreleased[i]
	}
	observations := s.storedObservationStates(ctx, candidatesByKey)
	season := core.Title{Key: seasonKey, ShowKey: showKey, Title: req.Title}
	searchCtx := sctx
	if mode == revealFollowUp {
		searchCtx = seasonCtx(ctx)
	}
	searchCtx, searchOp := s.startSpending(searchCtx, "search", "")
	qctx, cancel := context.WithTimeout(searchCtx, seasonRevealTimeout)
	releases, err := s.d.Search(qctx, req)
	cancel()
	s.finishSpending(ctx, searchOp, []spendingAnswer{{target: spendingTarget{title: season}, result: searchSpendingResult(releases, err)}})
	if ctx.Err() != nil {
		return
	}
	for i := range releases {
		if releases[i].Info.Title == "" && releases[i].Name != "" {
			releases[i].Info = releaseparse.Parse(releases[i].Name)
		}
	}

	kept, verifiedHashes, cachedFiles := s.cachedTorrentsForReveal(verifyContext(rctx), season, releases)

	type packState struct {
		checked bool
		known   bool
		match   func(*core.ReleaseTarget) bool
	}
	packs := map[string]packState{}
	inspectPack := func(raw core.Release) (func(*core.ReleaseTarget) bool, bool) {
		if s.d.PackFiles == nil || raw.Protocol != core.ProtocolTorrent || raw.InfoHash == "" {
			return nil, false
		}
		key := strings.ToLower(raw.InfoHash)
		if st, ok := packs[key]; ok && st.checked {
			return st.match, st.known
		}
		opCtx, op := s.startSpending(verifyContext(rctx), "check", raw.Indexer)
		pctx, stop := context.WithTimeout(opCtx, 15*time.Second)
		match, known := s.d.PackFiles(pctx, raw)
		stop()
		result := "unknown"
		if known {
			result = "verified"
		}
		s.finishSpending(ctx, op, []spendingAnswer{{target: spendingTarget{title: season, releaseName: raw.Name}, result: result}})
		packs[key] = packState{checked: true, known: known, match: match}
		return match, known
	}

	var feeds sourceSnapshot
	if s.d.Feeds != nil {
		feeds = snapshotSources(s.feedSources())
	}
	policy := s.policy()
	gp := s.currentGatePolicy()
	checksUsed := 0

	type verifiedEpisode struct {
		ep     core.Title
		rel    core.Release
		src    core.ReleaseFeed
		reason string
	}
	var revealed []verifiedEpisode

	evaluate := func(ep core.Title, kept []core.Release, verifiedHashes map[string]bool, cachedFiles map[string][][]debrid.File) *verifiedEpisode {
		if ctx.Err() != nil {
			return nil
		}
		type candidatePair struct {
			raw      core.Release
			accepted core.Release
		}
		var acceptedList []candidatePair
		var chosen *verifiedEpisode

		for _, raw := range kept {
			if !candidateMayMatchEpisode(raw, ep) {
				continue
			}
			accepted, reason, e := s.d.Validator.FeedCandidate(rctx, &ep, raw)
			if e != nil || reason != "" || unverifiableHTTPStream(accepted, accepted.Protocol) {
				continue
			}
			accepted = ensureEpisodeTarget(accepted, raw, ep)
			hashCached := accepted.Protocol == core.ProtocolTorrent && accepted.InfoHash != "" &&
				(verifiedHashes[accepted.InfoHash] || verifiedHashes[strings.ToLower(accepted.InfoHash)])

			lists := cachedFiles[strings.ToLower(accepted.InfoHash)]
			if hashCached && len(lists) > 0 && !cachedTorrentFilesMatch(lists, accepted.Target) {
				continue
			}
			if accepted.Info.FullSeason {
				// A season pack counts before TMDB's date only when its cached torrent
				// file list is verified to contain this specific episode.
				matches := len(lists) > 0
				if hashCached && !matches {
					match, known := inspectPack(raw)
					matches = known && match != nil && match(accepted.Target)
				}
				if hashCached && matches {
					src := revealFeedFor(feeds, accepted)
					chosen = &verifiedEpisode{
						ep:     ep,
						rel:    accepted,
						src:    src,
						reason: "Cached season pack verified to contain this episode",
					}
					break
				}
				continue
			}
			if hashCached {
				src := revealFeedFor(feeds, accepted)
				chosen = &verifiedEpisode{
					ep:     ep,
					rel:    accepted,
					src:    src,
					reason: "Cached debrid copy verified for in-progress season",
				}
				break
			}
			if accepted.Protocol == core.ProtocolHTTP || accepted.Protocol != core.ProtocolTorrent && checksUsed < seasonRevealMaxChecks {
				acceptedList = append(acceptedList, candidatePair{raw: raw, accepted: accepted})
			}
		}

		if chosen == nil && len(acceptedList) > 0 {
			sort.SliceStable(acceptedList, func(i, j int) bool {
				return acceptedList[i].accepted.Score > acceptedList[j].accepted.Score
			})
			top := acceptedList[0].accepted
			if top.Protocol != core.ProtocolHTTP {
				checksUsed++
			}
			checkDay := ""
			if mode == revealFollowUp && top.Protocol != core.ProtocolHTTP {
				var err error
				checkDay, err = s.spendPaced(ctx, "checks", 1, int64(cfg.Checks))
				if err != nil {
					return nil
				}
			}
			opCtx, op := s.startSpending(verifyContext(rctx), "check", top.Indexer)
			hctx, stop := context.WithTimeout(opCtx, 20*time.Second)
			verr := s.d.Validator.VerifyFeedCandidate(hctx, &ep, top)
			stop()
			if checkDay != "" {
				if ctx.Err() != nil || errors.Is(verr, core.ErrBudgetExhausted) {
					s.refundDay(ctx, checkDay, "checks", 1)
				} else {
					op.add("check", "", 1)
				}
			}
			s.finishSpending(ctx, op, []spendingAnswer{{target: spendingTarget{title: ep, releaseName: top.Name}, result: spendingResult(verr)}})
			if ctx.Err() != nil {
				return nil
			}
			if verr == nil {
				src := revealFeedFor(feeds, top)
				chosen = &verifiedEpisode{
					ep:     ep,
					rel:    top,
					src:    src,
					reason: "Source health checked for in-progress season",
				}
			}
		}

		return chosen
	}
	var missed []core.Title
	for _, ep := range unreleased {
		if ctx.Err() != nil {
			return
		}
		if chosen := evaluate(ep, kept, verifiedHashes, cachedFiles); chosen != nil {
			revealed = append(revealed, *chosen)
		} else {
			missed = append(missed, ep)
		}
	}
	// Search-only sources (Stremio add-ons) answer a season search with packs
	// only, so a drop released as single episodes needs its own lookup. The
	// earliest hidden episodes go first, a few per run.
	for i, ep := range missed {
		if i >= seasonRevealEpisodeSearches || ctx.Err() != nil {
			break
		}
		ereq := req
		ereq.Episode = ep.Episode
		ereq.EpisodeTitle = ep.Title
		ereq.EpisodeOrder = ep.EpisodeOrder
		ereq.Released = cmp.Or(ep.EpisodeAirDate, ep.Released)
		ereq.Anime = ep.IsAnime()
		if detector != nil {
			ereq.Daily = detector.EpisodeDateIdentified(&ep)
		}
		opCtx, op := s.startSpending(sctx, "search", "")
		ectx, stop := context.WithTimeout(opCtx, seasonRevealTimeout)
		found, err := s.d.Search(ectx, ereq)
		stop()
		s.finishSpending(ctx, op, []spendingAnswer{{target: spendingTarget{title: ep}, result: searchSpendingResult(found, err)}})
		if ctx.Err() != nil {
			return
		}
		for j := range found {
			if found[j].Info.Title == "" && found[j].Name != "" {
				found[j].Info = releaseparse.Parse(found[j].Name)
			}
		}
		ekept, ehashes, efiles := s.cachedTorrentsForReveal(verifyContext(rctx), ep, found)
		if chosen := evaluate(ep, ekept, ehashes, efiles); chosen != nil {
			revealed = append(revealed, *chosen)
		}
	}

	if len(revealed) == 0 {
		return
	}

	revealAt := s.now()
	revealTS := revealAt.Unix()
	keys := make([]core.RatingKey, 0, len(revealed))
	saved := revealed[:0]
	for _, item := range revealed {
		if item.src.ID != "" && s.rememberVerifiedReveal(ctx, item.src, item.ep, item.rel, policy, item.reason, revealTS, observations) {
			keys = append(keys, item.ep.Key)
			saved = append(saved, item)
		}
	}
	revealed = saved
	if len(revealed) == 0 {
		return
	}
	if err := s.recordPlayableEpisodes(ctx, keys, revealAt); err != nil {
		s.log.Warn("season reveal could not record playable episodes", "season", seasonKey, "error", err)
		return
	}
	if s.hasGateTable && gp != "" {
		for _, item := range revealed {
			_ = s.openGate(ctx, gp, item.ep.Key, item.src.ID, revealTS)
		}
	}
	for _, item := range revealed {
		follow.found(item.ep.Key)
	}
	s.clearVisibility()
}

func candidateMayMatchEpisode(r core.Release, ep core.Title) bool {
	if r.Name == "" && r.Info.Title == "" && len(r.Info.Seasons) == 0 && len(r.Info.Episodes) == 0 {
		return true
	}
	// This is a prefilter. FeedCandidate checks the local broadcast schedule
	// and explicit numbering before admitting a dated release.
	if match, daily := datedEpisodeCandidate(r, ep); daily {
		return match
	}
	if releaseparse.EpisodeMatches(r.Info, ep.Season, ep.Episode) || releaseparse.EpisodeMatchesAirDate(r.Info, cmp.Or(ep.EpisodeAirDate, ep.Released)) {
		return true
	}
	if r.Info.FullSeason {
		if len(r.Info.Seasons) == 0 {
			return true
		}
		for _, n := range r.Info.Seasons {
			if n == ep.Season {
				return true
			}
		}
	}
	return false
}

func datedEpisodeCandidate(rel core.Release, ep core.Title) (matches, daily bool) {
	released := cmp.Or(ep.EpisodeAirDate, ep.Released)
	date, daily := releaseparse.ReleaseBroadcastDate(rel, core.SearchRequest{
		Type: ep.Type, Season: ep.Season, Episode: ep.Episode, Released: released, Anime: ep.IsAnime(),
	})
	return daily && releaseparse.DailyEpisodeDateMatches(date, released), daily
}

func ensureEpisodeTarget(accepted, raw core.Release, ep core.Title) core.Release {
	baseID := cmp.Or(raw.ID, accepted.ID, strings.ToLower(accepted.InfoHash), accepted.Name)
	if accepted.Info.FullSeason || accepted.UsenetEpisodePack() {
		if accepted.Target == nil {
			target := core.ReleaseTarget{
				Season:       ep.Season,
				Episode:      ep.Episode,
				EpisodeTitle: ep.Title,
				PackID:       baseID,
			}
			accepted.Target = &target
			if baseID != "" && (accepted.ID == "" || accepted.ID == raw.ID) {
				accepted.ID = core.TargetReleaseID(baseID, target)
			}
		} else if accepted.ID == "" && baseID != "" {
			accepted.ID = core.TargetReleaseID(baseID, *accepted.Target)
		}
	}
	if accepted.ID == "" {
		accepted.ID = baseID
	}
	return accepted
}

func revealFeedFor(feeds sourceSnapshot, r core.Release) core.ReleaseFeed {
	src := feeds.origin(r)
	if src.ID == "" && feeds.canUseProbeOrigin(r) {
		src = core.ReleaseFeed{
			ID:         "probe",
			Name:       cmp.Or(r.Indexer, "probe"),
			Generation: "probe",
			Protocol:   r.Protocol,
			Supported:  true,
		}
	}
	return src
}

func (s *Service) rememberVerifiedReveal(ctx context.Context, src core.ReleaseFeed, ep core.Title, r core.Release, policy, reason string, nowTS int64, observations map[string]storedObsState) bool {
	if r.ID == "" {
		return true
	}
	st, exists := observations[observationKey(r.ID, ep.Key, src.ID)]
	guard, args := observationGuard(st.gen, st.revision, exists)
	revision, err := s.writeObservation(ctx, src, ep, r, policy, "", guard, args...)
	if err != nil {
		return false
	}
	q := queued{id: r.ID, key: ep.Key, source: src.ID, generation: src.Generation, revision: revision}
	applied, _ := s.completeObservation(ctx, q, "verified", reason, r.ID, policy, nowTS, nowTS+int64((6*time.Hour).Seconds()), 0, savedSourceCheck{nowTS, "verified", releaseCheckScopes(s.cfg()).forProtocol(cmp.Or(r.Protocol, src.Protocol))})
	if applied {
		s.publishConsoleEvidence(ctx, ep.Key, r, src.ID, policy, 1)
	}
	return applied
}

func (s *Service) cachedTorrentsForReveal(ctx context.Context, title core.Title, rs []core.Release) ([]core.Release, map[string]bool, map[string][][]debrid.File) {
	if !s.hasTorrentCacheCheck() {
		return rs, nil, nil
	}
	var hashes []string
	seen := map[string]bool{}
	for _, r := range rs {
		if r.Protocol == core.ProtocolTorrent && r.InfoHash != "" {
			key := strings.ToLower(r.InfoHash)
			if !seen[key] {
				seen[key] = true
				hashes = append(hashes, r.InfoHash)
			}
		}
	}
	if len(hashes) == 0 {
		return rs, nil, nil
	}
	opCtx, op := s.startSpending(ctx, "cache", "")
	cctx, cancel := context.WithTimeout(opCtx, 15*time.Second)
	cached, files, definitive := s.checkTorrentCache(cctx, hashes)
	cancel()
	var answers []spendingAnswer
	for _, r := range rs {
		if r.Protocol == core.ProtocolTorrent && r.InfoHash != "" {
			result := cacheSpendingResult(cached[r.InfoHash] || cached[strings.ToLower(r.InfoHash)], definitive)
			answers = append(answers, spendingAnswer{target: spendingTarget{title: title, releaseName: r.Name}, result: result})
		}
	}
	s.finishSpending(ctx, op, answers)
	if !definitive {
		return rs, nil, nil
	}
	verified := map[string]bool{}
	out := make([]core.Release, 0, len(rs))
	for _, r := range rs {
		if r.Protocol == core.ProtocolTorrent && r.InfoHash != "" {
			lower := strings.ToLower(r.InfoHash)
			if !cached[r.InfoHash] && !cached[lower] {
				continue
			}
			verified[r.InfoHash] = true
			verified[lower] = true
		}
		out = append(out, r)
	}
	return out, verified, files
}

// claimSeasonRevealSlot takes a season search within the season's cooldown
// and the server-wide hourly cap. retry is the earliest the next search of
// this season may start: after this one when claimed, otherwise when the
// cooldown or the hourly cap frees up.
func (s *Service) claimSeasonRevealSlot(ctx context.Context, seasonKey core.RatingKey, now time.Time) (claimed bool, retry time.Time) {
	if s.hasSeasonRevealTable {
		claimed, retry = s.claimStoredSeasonRevealSlot(ctx, seasonKey, now)
		if claimed {
			s.revealMu.Lock()
			s.revealChecked[seasonKey] = now
			s.revealMu.Unlock()
		}
		return claimed, retry
	}

	later := now.Add(seasonRevealCooldown)
	s.revealMu.Lock()
	if last := s.revealChecked[seasonKey]; !last.IsZero() && now.Sub(last) < seasonRevealCooldown {
		s.revealMu.Unlock()
		return false, last.Add(seasonRevealCooldown)
	}
	hourAgo := now.Add(-time.Hour)
	kept := s.revealRuns[:0]
	for _, at := range s.revealRuns {
		if at.After(hourAgo) {
			kept = append(kept, at)
		}
	}
	s.revealRuns = kept
	if len(s.revealRuns) >= seasonRevealHourlyMax {
		free := s.revealRuns[0].Add(time.Hour)
		s.revealMu.Unlock()
		return false, free
	}
	s.revealChecked[seasonKey] = now
	s.revealRuns = append(s.revealRuns, now)
	s.revealMu.Unlock()

	return true, later
}

// Record the slot before searching, under the shared cap used by every node.
func (s *Service) claimStoredSeasonRevealSlot(ctx context.Context, seasonKey core.RatingKey, now time.Time) (bool, time.Time) {
	later := now.Add(seasonRevealCooldown)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, later
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "availability:season-reveal"); err != nil {
		return false, later
	}
	var checkedAt int64
	err = tx.QueryRowContext(ctx, `SELECT checked_at FROM availability_season_reveal WHERE season_key=?`, int64(seasonKey)).Scan(&checkedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, later
	}
	if checkedAt > now.Add(-seasonRevealCooldown).Unix() {
		return false, time.Unix(checkedAt, 0).Add(seasonRevealCooldown)
	}
	err = tx.QueryRowContext(ctx, `SELECT checked_at FROM availability_season_reveal
 WHERE checked_at>0 AND checked_at>? ORDER BY checked_at DESC LIMIT 1 OFFSET ?`,
		now.Add(-time.Hour).Unix(), seasonRevealHourlyMax-1).Scan(&checkedAt)
	if err == nil {
		return false, time.Unix(checkedAt, 0).Add(time.Hour)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, later
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO availability_season_reveal(season_key,checked_at)
 VALUES(?,?) ON CONFLICT(season_key) DO UPDATE SET checked_at=excluded.checked_at`, int64(seasonKey), now.Unix())
	return err == nil && tx.Commit() == nil, later
}

func (s *Service) seasonEpisodes(ctx context.Context, seasonKey core.RatingKey) ([]core.Title, error) {
	if all, ok := s.d.Catalog.(interface {
		SeasonEpisodesAll(context.Context, core.RatingKey) ([]core.Title, error)
	}); ok {
		return all.SeasonEpisodesAll(ctx, seasonKey)
	}
	return nil, nil
}

func (s *Service) playableEpisodeReleases(ctx context.Context, episodes []core.Title) map[core.RatingKey]time.Time {
	if src, ok := s.d.Catalog.(interface {
		PlayableEpisodeReleases(context.Context, []core.RatingKey) (map[core.RatingKey]time.Time, error)
	}); ok {
		keys := make([]core.RatingKey, len(episodes))
		for i, ep := range episodes {
			keys[i] = ep.Key
		}
		if got, err := src.PlayableEpisodeReleases(ctx, keys); err == nil {
			return got
		}
	}
	return nil
}

func (s *Service) episodeReleased(ep core.Title, now time.Time, playable map[core.RatingKey]time.Time) bool {
	if ep.IsReleased(now) {
		return true
	}
	if at, ok := playable[ep.Key]; ok && !at.IsZero() && !at.After(now) {
		return true
	}
	return false
}

func (s *Service) latestStartedSeason(ctx context.Context, showKey core.RatingKey) core.RatingKey {
	if latest, ok := s.d.Catalog.(interface {
		LatestStartedSeason(context.Context, core.RatingKey) (core.RatingKey, error)
	}); ok {
		sk, err := latest.LatestStartedSeason(ctx, showKey)
		if err == nil {
			return sk
		}
	}
	return 0
}
