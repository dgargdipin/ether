package resolver

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// ReleaseChoices returns the uncurated set of eligible releases. The caller
// controls whether this request may start indexer work.
func (s *Service) ReleaseChoices(ctx context.Context, req core.ResolveRequest, live bool) ([]core.ReleaseVariant, error) {
	t := req.Title
	if t == nil || t.Key.IsPluginKey() || (t.Type != core.TypeMovie && t.Type != core.TypeEpisode) {
		return nil, nil
	}
	sreq := s.cachedSearchRequest(t)
	var results []core.Release
	entry, found := s.searchEntryFor(sreq)
	if found {
		results = slices.Clone(entry.results)
	}
	// known reports that the title's release set is known: its search has
	// completed. A Plex list then ranks every member (MenuRank); before
	// that only the members that lead the order whatever the search finds.
	known := found && entry.completeForVersionSlots()
	var searchErr error
	// Keep the previous results when a partial search or an unavailable
	// indexer does not return them again.
	if live {
		ctx = core.WithIndexerPurpose(core.WithoutLocalResponse(ctx), core.IndexerPurposeDetail)
		query := s.searchRequest(ctx, t)
		var fresh []core.Release
		// The detail budget only permits live indexer work on a fresh
		// search. The Plex handler rate-limits this explicit request.
		fresh, _, searchErr = s.searchWithNumbering(ctx, &query, true)
		if searchErr == nil {
			sreq = query
			results = append(fresh, novelReleases(fresh, results)...)
			known = true
		}
		s.observeReleaseSearch(context.WithValue(ctx, requestBookkeepingKey{}, true), t, results)
	}
	// A positional (Plex) list numbers the title's release set
	// (release_set.go) in its stable order (MenuRank): the set ranked from
	// descriptors, with the owner's pin and local files, never the viewer's
	// history, a probe or a health verdict. A member that a check now
	// rejects keeps its number and its row; playing it fails over to an
	// equivalent copy or says the version is unavailable.
	var pool positionalPool
	positional := positionalMenu(req)
	if positional {
		dec := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(t, s.membershipFor(ctx, t)))
		preq := req
		preq.Client = dec.caps
		pool = s.positionalMenuPool(ctx, preq, dec.profile, s.languageVersionLanguages(dec.profile, req.User), nil, known)
		if core.MenuChoices(ctx) && !live {
			return s.menuReleaseChoices(ctx, req, dec.profile, pool), nil
		}
		for _, r := range pool.members {
			results = withRelease(results, r)
		}
	}
	results = s.withVaultVersionSources(ctx, t, results)
	members := map[string]bool{}
	// The owner's pin, the viewer's remembered pick and the release being
	// resumed are always offered, and a bounded version list always lists
	// them (AlwaysListed): a pick the viewer made or is resuming must not
	// drop out because other copies became ready.
	var kept []core.Release
	pinID := ""
	if pin, ok := s.PinFor(t.Key); ok {
		results = withRelease(results, pin.Release)
		kept = append(kept, pin.Release)
		members[pin.Release.ID], pinID = true, pin.Release.ID
	}
	if vc := s.viewerTitleChoiceForResolve(ctx, req, nil); vc != nil {
		results = withRelease(results, vc.Release)
		kept = append(kept, vc.Release)
	}
	if played, ok := s.playedReleaseForSlots(req); ok {
		results = withRelease(results, played)
		kept = append(kept, played)
	}
	results = s.menuLocalFiles(ctx, req, results)
	if len(results) == 0 {
		return nil, searchErr
	}
	var choices []core.ReleaseVariant
	var err error
	if positional {
		choices, err = s.rankReleaseChoicesWithPool(ctx, req, sreq, results, pool)
	} else {
		choices, err = s.rankReleaseChoicesWithMembers(ctx, req, sreq, results, members, pinID, known)
	}
	published := make([]core.Release, 0, len(choices))
	for i, choice := range choices {
		published = append(published, choice.Release)
		choices[i].AlwaysListed = slices.ContainsFunc(kept, func(r core.Release) bool { return sameReleaseFile(r, choice.Release) })
	}
	s.rememberReleases(t, published)
	return choices, err
}

// menuReleaseChoices is ReleaseChoices for a positional version list
// (core.MenuChoices): the release set's members in the stable order, with
// the always-listed releases, read from the memoized pool. It ranks nothing
// on the request path and reads a bounded number of rows (the set is at
// most maxReleaseSetMembers releases).
func (s *Service) menuReleaseChoices(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, pool positionalPool) []core.ReleaseVariant {
	t := req.Title
	ordered := pool.ordered()
	var kept []core.Release
	if pin, ok := s.PinFor(t.Key); ok && !req.Client.Download {
		kept = append(kept, pin.Release)
	}
	if vc := s.viewerTitleChoiceForResolve(ctx, req, nil); vc != nil {
		kept = append(kept, vc.Release)
	}
	if played, ok := s.playedReleaseForSlots(req); ok {
		kept = append(kept, played)
	}
	rels := make([]core.Release, 0, len(ordered)+len(kept))
	ranks := make([]int, 0, len(ordered)+len(kept))
	for _, c := range ordered {
		rels = append(rels, pool.offered(c.rel))
		ranks = append(ranks, pool.ranks[stableFileIdentity(c.rel)])
	}
	for _, r := range kept {
		if !slices.ContainsFunc(rels, func(o core.Release) bool { return sameReleaseFile(o, r) }) {
			rels = append(rels, r)
			ranks = append(ranks, 0)
		}
	}
	if len(rels) == 0 {
		return nil
	}
	ids := make([]string, len(rels))
	for i, r := range rels {
		ids[i] = r.ID
	}
	verified := s.verifiedAmong(ctx, ids)
	probeCtx := s.withProbePage(ctx, rels)
	wanted := wantedAudio(profile, req.User, s.catalogLanguage())
	out := make([]core.ReleaseVariant, 0, len(rels))
	for i, rel := range rels {
		info, ok := s.probedMediaIn(probeCtx, rel)
		if !ok || info.Video() == nil {
			info = estimateVariantInfo(t, sizedForEpisode(rel), wanted)
		}
		availability, note := s.classifyVariantAvailabilityWithVerification(t.Key, rel, false, true, func() bool {
			return verified[rel.ID]
		})
		if availability == core.VersionFetch && rel.Protocol == core.ProtocolUsenet && vault.KeyOf(rel) != "" {
			availability, note = core.VersionCached, ""
		}
		out = append(out, core.ReleaseVariant{ID: rel.ID, Label: releaseparse.VersionLabel(rel, rel.Size),
			Edition: rel.Info.Edition, Release: rel, Info: info, Availability: availability, AvailabilityNote: note,
			MenuRank: ranks[i], MenuKnown: pool.known, MenuRanked: true,
			AlwaysListed: slices.ContainsFunc(kept, func(r core.Release) bool { return sameReleaseFile(r, rel) })})
	}
	s.rememberReleases(t, rels)
	return out
}

// rankReleaseChoicesWithPool is rankReleaseChoices for a positional list:
// every eligible release for the release list, numbered by the pool's
// stable order, and every member of the set listed even when a check now
// rejects it (marked unavailable), so its number never passes to another.
func (s *Service) rankReleaseChoicesWithPool(ctx context.Context, req core.ResolveRequest, sreq core.SearchRequest, results []core.Release, pool positionalPool) ([]core.ReleaseVariant, error) {
	choices, err := s.rankReleaseChoicesWithMembers(ctx, req, sreq, results, nil, "", pool.known)
	if err != nil {
		return choices, err
	}
	rankByID := map[string]int{}
	ordered := pool.ordered()
	for _, c := range ordered {
		rankByID[c.rel.ID] = pool.ranks[stableFileIdentity(c.rel)]
	}
	listed := map[string]bool{}
	for i := range choices {
		choices[i].MenuRank = rankByID[choices[i].Release.ID]
		listed[choices[i].Release.ID] = true
	}
	wanted := wantedAudio(s.ProfileFor(req.Client, req.User), req.User, s.catalogLanguage())
	for _, c := range ordered {
		if listed[c.rel.ID] {
			continue
		}
		rel := pool.offered(c.rel)
		choices = append(choices, core.ReleaseVariant{ID: rel.ID, Label: releaseparse.VersionLabel(rel, rel.Size),
			Edition: rel.Info.Edition, Release: rel, Info: estimateVariantInfo(req.Title, sizedForEpisode(rel), wanted),
			Availability: core.VersionUnavailable, AvailabilityNote: "Not available right now",
			MenuRank: rankByID[c.rel.ID], MenuKnown: pool.known, MenuRanked: true})
	}
	return choices, nil
}

func (s *Service) rankReleaseChoices(ctx context.Context, req core.ResolveRequest, sreq core.SearchRequest, results []core.Release) ([]core.ReleaseVariant, error) {
	return s.rankReleaseChoicesWithMembers(ctx, req, sreq, results, nil, "", false)
}

// rankReleaseChoicesWithMembers ranks the choices ready copies first, for
// the release list, and numbers each member of the title's release set by
// its place in the positional menu's stable order (MenuRank), for a Plex
// version list. known marks a fully known set.
func (s *Service) rankReleaseChoicesWithMembers(ctx context.Context, req core.ResolveRequest, sreq core.SearchRequest, results []core.Release, members map[string]bool, pinID string, known bool) ([]core.ReleaseVariant, error) {
	if len(results) == 0 {
		return nil, nil
	}
	ctx = withAlternateTVDBLookupBudget(ctx)
	dec := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = dec.caps
	ranked, _, err := s.rankCandidatesLocal(forVersionMenu(ctx), req, sreq, dec.profile, results, nil, "", false)
	if err != nil {
		return nil, err
	}
	wanted := wantedAudio(dec.profile, req.User, s.catalogLanguage())
	videoOff, _ := s.transcodeSettingsFor(req.Client)
	var memberCands []candidate
	for _, c := range clearIdentityVariants(ranked) {
		if members[c.rel.ID] {
			memberCands = append(memberCands, c)
		}
	}
	menuRanks := stableMenuRanks(dec.profile, pinID, memberCands)
	var ready, other []core.ReleaseVariant
	ids := make([]string, 0, len(ranked))
	for _, candidate := range ranked {
		ids = append(ids, candidate.rel.ID)
	}
	verified := s.verifiedAmong(ctx, ids)
	seen := make(map[string]bool, len(ranked))
	for _, candidate := range clearIdentityVariants(ranked) {
		rel := candidate.rel
		if seen[rel.ID] || (videoOff && candidate.videoPenalty > 0) {
			continue
		}
		info := candidate.media
		if !releaseChoiceFits(req, dec.profile, rel, info) {
			continue
		}
		seen[rel.ID] = true
		if !candidate.videoProbed {
			info = estimateVariantInfo(req.Title, sizedForEpisode(rel), wanted)
		}
		availability, note := s.classifyVariantAvailabilityWithVerification(req.Title.Key, rel, false, true, func() bool {
			return verified[rel.ID]
		})
		// withVaultVersionSources only adds verified Usenet descriptors.
		if availability == core.VersionFetch && rel.Protocol == core.ProtocolUsenet && vault.KeyOf(rel) != "" {
			availability, note = core.VersionCached, ""
		}
		v := core.ReleaseVariant{ID: rel.ID, Label: releaseparse.VersionLabel(rel, rel.Size),
			Edition: rel.Info.Edition, Release: rel, Info: info, DisplayFacts: displayFactsFromRelease(rel), Availability: availability, AvailabilityNote: note,
			MenuRank: menuRanks[stableFileIdentity(rel)], MenuKnown: known, MenuRanked: true}
		if availability == core.VersionInstant || availability == core.VersionCached {
			ready = append(ready, v)
		} else {
			other = append(other, v)
		}
	}
	return append(ready, other...), nil
}

// CheckReleaseChoice checks a previously listed release against current
// policy. A fresh probe can reveal that the actual file exceeds its label.
func (s *Service) CheckReleaseChoice(ctx context.Context, req core.ResolveRequest, release core.Release, actual core.MediaInfo) error {
	dec := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = dec.caps
	if !releaseChoiceFits(req, dec.profile, release, actual) {
		return core.ErrVersionUnavailable
	}
	sreq := s.cachedSearchRequest(req.Title)
	results, _ := s.peekSearchCacheFor(sreq)
	results = withRelease(results, release)
	if isNativeLocalFile(release) {
		results = s.menuLocalFiles(ctx, req, results)
	}
	choices, err := s.rankReleaseChoices(ctx, req, sreq, results)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(choices, func(v core.ReleaseVariant) bool {
		return v.ID == release.ID && v.Availability != core.VersionUnavailable
	}) {
		return core.ErrVersionUnavailable
	}
	return nil
}

func releaseChoiceFits(req core.ResolveRequest, profile core.QualityProfile, rel core.Release, info core.MediaInfo) bool {
	if releaseAboveProfile(rel, req.Title, profile, false) {
		return false
	}
	if video := info.Video(); !info.Estimated && video != nil {
		rel.Info.Height = core.ResolutionTier(video.Width, video.Height)
		rel.Info.DolbyVision = video.DolbyVision
		rel.Info.HDR10 = video.ColorTransfer == "smpte2084"
	}
	return !releaseAboveProfile(rel, req.Title, profile, false) &&
		(req.Client.QualityRuleMaxHeight <= 0 || rel.Info.Height <= req.Client.QualityRuleMaxHeight)
}
