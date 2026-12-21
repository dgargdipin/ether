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
	results, _ := s.peekSearchCacheFor(sreq)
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
		}
		s.observeReleaseSearch(context.WithValue(ctx, requestBookkeepingKey{}, true), t, results)
	}
	results = s.withVaultVersionSources(ctx, t, results)
	if pin, ok := s.PinFor(t.Key); ok {
		results = withRelease(results, pin.Release)
	}
	if played, ok := s.playedReleaseForSlots(req); ok {
		results = withRelease(results, played)
	}
	results = s.menuLocalFiles(ctx, req, results)
	if len(results) == 0 {
		return nil, searchErr
	}
	choices, err := s.rankReleaseChoices(ctx, req, sreq, results)
	published := make([]core.Release, 0, len(choices))
	for _, choice := range choices {
		published = append(published, choice.Release)
	}
	s.rememberReleases(t, published)
	return choices, err
}

func (s *Service) rankReleaseChoices(ctx context.Context, req core.ResolveRequest, sreq core.SearchRequest, results []core.Release) ([]core.ReleaseVariant, error) {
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
	var ready, other []core.ReleaseVariant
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
		availability, note := s.classifyVariantAvailability(ctx, req.Title.Key, rel, false, true)
		// withVaultVersionSources only adds verified Usenet descriptors.
		if availability == core.VersionFetch && rel.Protocol == core.ProtocolUsenet && vault.KeyOf(rel) != "" {
			availability, note = core.VersionCached, ""
		}
		v := core.ReleaseVariant{ID: rel.ID, Label: releaseparse.VersionLabel(rel, rel.Size),
			Edition: rel.Info.Edition, Release: rel, Info: info, DisplayFacts: displayFactsFromRelease(rel), Availability: availability, AvailabilityNote: note}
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
