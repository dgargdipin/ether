package app

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// surfaceEditions exposes probed local copies and release variants.
type surfaceEditions struct {
	app     *App
	surface string
}

func (s surfaceEditions) editionContext(ctx context.Context) context.Context {
	if s.surface != "" {
		return core.WithLiveApp(ctx, s.surface)
	}
	return ctx
}

func (s surfaceEditions) Editions(ctx context.Context, viewer *core.Viewer, _ core.Device, key core.RatingKey) ([]frontend.Version, error) {
	if !localEditionsEnabled || s.app == nil {
		return nil, nil
	}
	title, err := s.app.cachedViewerTitle(s.editionContext(ctx), viewer, key)
	if err != nil || title == nil {
		return nil, nil
	}
	variants, err := localEditionVariants(s.app.opts.DataDir, title)
	if err != nil || len(variants) == 0 {
		return nil, err
	}
	out := make([]frontend.Version, 0, len(variants))
	for _, variant := range variants {
		version := frontendVersion(title, variant)
		if name := probedFileName(variant.Label); name != "" {
			version.FileName = name
		}
		out = append(out, version)
	}
	return out, nil
}

// probedFileName accepts a local edition label only when it is the probed
// file's basename. Release titles and indexer names are not file names.
func probedFileName(label string) string {
	if label == "" || strings.ContainsAny(label, `/\`) {
		return ""
	}
	switch strings.ToLower(strings.TrimPrefix(filepath.Ext(label), ".")) {
	case "mkv", "mp4", "m4v", "avi", "mov", "wmv", "webm", "mpg", "mpeg", "ts", "m2ts", "mpegts":
		return label
	default:
		return ""
	}
}

func (s surfaceEditions) EditionsMany(ctx context.Context, viewer *core.Viewer, _ core.Device, keys []core.RatingKey) (map[core.RatingKey][]frontend.Version, error) {
	out := map[core.RatingKey][]frontend.Version{}
	if !localEditionsEnabled || s.app == nil || s.app.catalog == nil || len(keys) == 0 {
		return out, nil
	}
	titles, err := s.app.cachedViewerTitles(s.editionContext(ctx), viewer, keys)
	if err != nil {
		return nil, err
	}
	list := make([]core.Title, 0, len(titles))
	for _, key := range keys {
		title, ok := titles[key]
		if ok && title.Key == key {
			list = append(list, title)
		}
	}
	variants, err := localEditionVariantsMany(s.app.opts.DataDir, list)
	if err != nil {
		return nil, err
	}
	for key, copies := range variants {
		title := titles[key]
		versions := make([]frontend.Version, 0, len(copies))
		for _, variant := range copies {
			version := frontendVersion(&title, variant)
			if name := probedFileName(variant.Label); name != "" {
				version.FileName = name
			}
			versions = append(versions, version)
		}
		out[key] = versions
	}
	return out, nil
}

func (s surfaceEditions) Variants(ctx context.Context, req core.ResolveRequest, max int) ([]core.ReleaseVariant, error) {
	if s.app == nil {
		return nil, nil
	}
	if req.Title != nil && req.Title.Key != 0 && s.app.isKindPlaybackKey(req.Title.Key) {
		vctx := ctx
		if s.surface != "" {
			vctx = core.WithLiveApp(vctx, s.surface)
		}
		if core.IndexerPurpose(vctx) == core.IndexerPurposeOther {
			vctx = core.WithIndexerPurpose(vctx, core.IndexerPurposeDetail)
		}
		vctx = core.WithKindStereoPolicy(vctx, core.KindStereoPolicy{Client: req.Client})
		variants, err := s.app.pluginKindVersions(vctx, req.User, req.Title.Key)
		if err != nil || len(variants) == 0 {
			return nil, err
		}
		if s.app.playback != nil {
			variants = s.app.playback.WithCachedVariantInfo(ctx, req.User, req.Title, variants)
		}
		if max > 0 && len(variants) > max {
			variants = variants[:max]
		}
		return variants, nil
	}
	if s.app.resolver == nil {
		return nil, nil
	}
	req.User = s.app.withEffectiveLanguages(ctx, req.User)
	resume := s.addMenuResume(ctx, &req)
	req.StepAside = s.stepAsideHolds(req.Client.Protocol, req.Title)
	variants, err := s.app.resolver.Variants(ctx, req, max)
	if err == nil && s.app.playback != nil {
		variants = s.app.playback.WithCachedVariantInfo(ctx, req.User, req.Title, variants)
		applyMenuResume(req, variants, resume)
	}
	s.app.projectVersionAudio(ctx, req, variants)
	return variants, err
}

func (s surfaceEditions) SourceOverrideID(req core.ResolveRequest) string {
	if s.app == nil || s.app.resolver == nil {
		return ""
	}
	return s.app.resolver.SourceOverrideID(req)
}

// addMenuResume supplies the release and its validated probe together. The
// menu can use the probe even when the search descriptor lacks file bindings
// learned when playback opened the release.
func (s surfaceEditions) addMenuResume(ctx context.Context, req *core.ResolveRequest) core.MediaInfo {
	if req.PlayedRelease != "" || s.app.playback == nil || req.User == nil || req.Title == nil {
		return core.MediaInfo{}
	}
	info, played, selector, ok := s.app.playback.ResumedVersionForTitle(ctx, req.User, req.Title, req.Client)
	if !ok {
		return core.MediaInfo{}
	}
	req.PlayedRelease, req.PlayedSelector, req.PlayedReleaseRecord = played.ID, selector, &played
	req.ResumePlayback = s.app.playback.ResumeInProgress(ctx, req.User.ID, req.Title.Key)
	return info
}

func applyMenuResume(req core.ResolveRequest, variants []core.ReleaseVariant, info core.MediaInfo) {
	if len(variants) == 0 || !variants[0].Auto || !info.HasPlayableMedia() || req.PlayedReleaseRecord == nil {
		return
	}
	auto, played := &variants[0], req.PlayedReleaseRecord
	if auto.Release.ID == played.ID && auto.Release.SelectedFileScope() == played.SelectedFileScope() {
		auto.Info = info
	}
}

func (s surfaceEditions) stepAsideHolds(protocol core.Protocol, title *core.Title) bool {
	if s.surface != "" {
		protocol = core.Protocol(s.surface)
	}
	return s.app.newStepAsideFor(protocol).HoldsTitle(title)
}

func (s surfaceEditions) VersionDiscoveryOnPlay(ctx context.Context, viewer *core.Viewer, title *core.Title) bool {
	if s.app == nil || title == nil {
		return false
	}
	if s.stepAsideHolds("", title) {
		return true
	}
	media := s.app.localMediaService()
	if media == nil {
		return false
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	switch title.Type {
	case core.TypeMovie:
		return media.HasLocalFile(ctx, localmedia.IdentityFromIDs(title.IDs, "movie"), -1, 0)
	case core.TypeEpisode:
		return media.HasLocalFile(ctx, localmedia.IdentityFromIDs(title.ShowIDs, "episode"), title.Season, title.Episode)
	default:
		return false
	}
}

// LookupTitlePage returns display facts without preparing a playback session.
func (s surfaceEditions) LookupTitlePage(ctx context.Context, req core.ResolveRequest, searchAll bool) (core.MediaInfo, bool) {
	if s.app == nil || s.app.resolver == nil || req.Title == nil || s.app.isKindPlaybackKey(req.Title.Key) {
		return core.MediaInfo{}, false
	}
	if !searchAll {
		ctx = core.WithUnattendedSearch(ctx)
	}
	req.User = s.app.withEffectiveLanguages(ctx, req.User)
	copies := s.app.resolver.TitlePageCopies(ctx, req, searchAll)
	if len(copies) == 0 || ctx.Err() != nil {
		return core.MediaInfo{}, false
	}
	if searchAll || s.app.playback == nil {
		return copies[0].Info, true
	}
	copy := s.app.playback.WithCachedVariantInfo(ctx, req.User, req.Title, copies[:1])[0]
	if copy.Info.Estimated && ctx.Err() == nil {
		if info, ok := s.app.playback.ReadTitlePageTorrent(ctx, copy.Release); ok {
			return info, true
		}
	}
	return copy.Info, ctx.Err() == nil
}

func (s surfaceEditions) RefillSearchCache(t *core.Title) <-chan struct{} {
	if s.app == nil || s.app.resolver == nil || t == nil || s.app.isKindPlaybackKey(t.Key) {
		return nil
	}
	return s.app.resolver.RefillSearchCache(t)
}

func (s surfaceEditions) Available(ctx context.Context, key core.RatingKey) (bool, bool) {
	if s.app == nil {
		return false, false
	}
	if fileID, ok := key.LocalFileID(); ok && s.app.spikeLibrary == nil {
		if svc := s.app.localMediaService(); svc != nil {
			if _, _, err := svc.GetPersonalItem(ctx, fileID); err == nil {
				return true, true
			}
		}
		return false, true
	}
	if s.app.resolver == nil {
		return false, false
	}
	return s.app.resolver.Available(ctx, key)
}

func (s surfaceEditions) VersionSourceUnavailable(item core.RatingKey, release core.Release) bool {
	return s.app != nil && s.app.resolver != nil && s.app.resolver.VersionSourceUnavailable(item, release)
}

func (s surfaceEditions) WithListedVersionPage(ctx context.Context, titles []core.Title) context.Context {
	if s.app == nil {
		return ctx
	}
	return s.app.libProfiles.withVideoPage(ctx, titles)
}

func (s surfaceEditions) WithHubVersionPage(ctx context.Context, viewer *core.Viewer, titles []core.Title) context.Context {
	ctx = s.WithListedVersionPage(ctx, titles)
	if s.app != nil && s.app.resolver != nil {
		if local := s.app.localMediaService(); local != nil {
			ctx = s.app.resolver.WithNativeLocalFilePage(ctx, titles, func(ctx context.Context, requests []core.SearchRequest) context.Context {
				return local.WithReleasePage(ctx, viewer, requests)
			})
		}
		// Each card ranks its local files and cached streaming releases.
		// Read their facts once for the page, after the local-file page.
		ctx = s.app.resolver.WithVersionPage(ctx, viewer, titles)
		ctx = s.app.resolver.WithVersionEpisodeIdentityPage(ctx, viewer, titles, s.surface == "plex", func(title *core.Title) bool {
			return s.stepAsideHolds("", title)
		}, s.app.catalog)
	}
	return ctx
}

func (s surfaceEditions) WithOnDeckVersionCandidates(ctx context.Context, titles []core.Title) context.Context {
	if s.app == nil || s.app.availability == nil || s.app.resolver == nil {
		return ctx
	}
	var keys []core.RatingKey
	for i := range titles {
		title := &titles[i]
		if kind := title.Key.Kind(); kind != core.KindMovie && kind != core.KindEpisode {
			continue
		}
		if !s.app.isKindPlaybackKey(title.Key) && !s.stepAsideHolds("plex", title) {
			keys = append(keys, title.Key)
		}
	}
	return s.app.availability.WithVersionCandidatePage(ctx, keys)
}

func (s surfaceEditions) EstimateReleaseMedia(t *core.Title, rel core.Release, wanted []string) core.MediaInfo {
	if s.app == nil || s.app.resolver == nil {
		return core.MediaInfo{}
	}
	return s.app.resolver.EstimateReleaseMedia(t, rel, wanted)
}

func (s surfaceEditions) StoredKindMedia(ctx context.Context, viewer *core.Viewer, key core.RatingKey) *core.MediaInfo {
	if s.app == nil || s.app.pluginsRT == nil || s.app.pluginsRT.kindResolver == nil || viewer == nil || !key.IsPluginKey() {
		return nil
	}
	return s.app.pluginsRT.kindResolver.StoredFileMedia(core.WithLiveApp(ctx, s.surface), viewer, key)
}

func (s surfaceEditions) StoredKindMediaPage(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) map[core.RatingKey]core.MediaInfo {
	a := s.app
	if a == nil || a.pluginsRT == nil || a.pluginsRT.kindResolver == nil || viewer == nil {
		return nil
	}
	catalog := a.pluginsRT.kindCatalog
	if catalog == nil {
		return nil
	}
	ctx = core.WithLiveApp(ctx, s.surface)
	return a.pluginsRT.kindResolver.StoredFileMediaPage(ctx, viewer, keys, func(ctx context.Context, parents []core.RatingKey) map[core.RatingKey]bool {
		if len(parents) == 0 {
			return nil
		}
		user, err := a.users.PolicyUser(ctx, viewer.ID)
		if err != nil || user == nil {
			return nil
		}
		items, err := catalog.ItemsMany(core.WithNoContainerExpand(ctx), parents)
		if err != nil {
			return nil
		}
		for key, item := range items {
			rating := item.Title.ContentRating
			if (user.MaxContentRating != "" && rating != "" && contentrating.Exceeds(rating, user.MaxContentRating)) ||
				!experience.TitleAllowedContext(ctx, a.safety, user, &item.Title) {
				delete(items, key)
			}
		}
		return a.pluginLibraryGrants(ctx, catalog, user, items)
	})
}

// PublishedVersionSlots is the list read (labels off) of a title whose
// release set this process holds. Plugin and local items keep their own
// list reads, which never call out (VersionSlots).
func (s surfaceEditions) PublishedVersionSlots(ctx context.Context, req core.ResolveRequest, max int) ([]core.ReleaseVariant, bool) {
	if s.app == nil {
		return nil, true
	}
	if req.Title != nil && s.app.resolver != nil && !s.app.isKindPlaybackKey(req.Title.Key) && !s.app.resolver.ReleaseSetPublished(req.Title) {
		return nil, false
	}
	versions, err := s.VersionSlots(core.WithLocalResponse(ctx), req, max, false)
	return versions, err == nil
}

func (s surfaceEditions) VersionSlots(ctx context.Context, req core.ResolveRequest, max int, labels bool) ([]core.ReleaseVariant, error) {
	if s.app == nil {
		return nil, nil
	}
	// A plugin kind item's version menu is its /resolve sources (Auto +
	// remaining releases), listed through the KindResolver cache. Never call
	// plugin /resolve on list renders (labels == false); only on detail or
	// play intent (labels == true). Personal local-file items are local SQLite
	// reads and return their instant local source directly.
	if req.Title != nil && req.Title.Key != 0 && s.app.isKindPlaybackKey(req.Title.Key) {
		if !labels && req.Title.Key.IsPluginKey() {
			return nil, nil
		}
		vctx := ctx
		if s.surface != "" {
			vctx = core.WithLiveApp(vctx, s.surface)
		}
		if core.IndexerPurpose(vctx) == core.IndexerPurposeOther {
			vctx = core.WithIndexerPurpose(vctx, core.IndexerPurposeDetail)
		}
		vctx = core.WithKindStereoPolicy(vctx, core.KindStereoPolicy{Client: req.Client})
		variants, err := s.app.pluginKindVersions(vctx, req.User, req.Title.Key)
		if err != nil || len(variants) == 0 {
			return nil, err
		}
		if s.app.playback != nil {
			variants = s.app.playback.WithCachedVariantInfo(ctx, req.User, req.Title, variants)
		}
		if max > 0 && len(variants) > max {
			variants = variants[:max]
		}
		return variants, nil
	}
	if req.Title != nil {
		if vs, ok := labMediaVariants(s.app.opts.DataDir, req.Title); ok {
			for i := range vs {
				vs[i].Availability = core.VersionInstant
				vs[i].Label = releaseparse.VersionLabelFromMedia(vs[i].Release, vs[i].Info)
			}
			return vs, nil
		}
	}
	if s.app.resolver == nil {
		return nil, nil
	}
	var resume core.MediaInfo
	if labels {
		req.User = s.app.withEffectiveLanguages(ctx, req.User)
		resume = s.addMenuResume(ctx, &req)
	}
	req.StepAside = s.stepAsideHolds(req.Client.Protocol, req.Title)
	versions, err := s.app.resolver.VersionSlots(ctx, req, max, labels)
	if err == nil && s.app.playback != nil {
		if labels {
			versions = s.app.playback.WithCachedVariantInfo(ctx, req.User, req.Title, versions)
			applyMenuResume(req, versions, resume)
		} else if req.Title != nil && core.CanReadTitleTrackFacts(ctx, req.Title.Key) && s.app.cfg.Read().RemuxDB.Enabled {
			s.enrichListedVersionFacts(ctx, req, max, versions)
		}
	}
	if labels {
		s.app.projectVersionAudio(ctx, req, versions)
	}
	return versions, err
}

// enrichListedVersionFacts uses the concrete cached releases to look up
// tracks while retaining each lightweight slot's issued identity.
func (s surfaceEditions) enrichListedVersionFacts(ctx context.Context, req core.ResolveRequest, max int, versions []core.ReleaseVariant) {
	if len(versions) == 0 {
		return
	}
	cached := s.app.resolver.CachedVersionSlotSources(ctx, req, max)
	sources := slices.Clone(versions)
	for i := range sources {
		v := &sources[i]
		if v.Release.ID != "" && !strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix) {
			continue
		}
		if at := slices.IndexFunc(cached, func(candidate core.ReleaseVariant) bool {
			return candidate.ID == v.ID && candidate.Release.ID != "" && !strings.HasPrefix(candidate.Release.ID, core.VersionSelectorPrefix)
		}); at >= 0 {
			*v = cached[at]
		}
	}
	facts := s.app.playback.WithCachedVariantInfo(ctx, req.User, req.Title, sources)
	for i := range facts {
		if facts[i].Info.ExternalProbe {
			versions[i].Info, versions[i].SourceEstimate = facts[i].Info, facts[i].SourceEstimate
		}
	}
}

func (s surfaceEditions) CachedDiscVariants(ctx context.Context, observed map[core.RatingKey]core.ReleaseVariant) map[core.RatingKey][]core.ReleaseVariant {
	if s.app == nil || s.app.resolver == nil {
		return nil
	}
	return s.app.resolver.CachedDiscVariants(ctx, observed)
}

func (s surfaceEditions) ViewerChoiceFor(ctx context.Context, viewer *core.Viewer, title *core.Title) (*core.ViewerChoiceSummary, error) {
	if s.app == nil || s.app.resolver == nil {
		return nil, nil
	}
	return s.app.resolver.ViewerChoiceSummary(ctx, viewer, title)
}

func (s surfaceEditions) ClearViewerChoice(ctx context.Context, viewer *core.Viewer, title *core.Title, scope string) (bool, error) {
	if s.app == nil || s.app.resolver == nil || viewer == nil {
		return false, nil
	}
	return s.app.resolver.ClearViewerChoice(ctx, viewer.ID, title, scope)
}

var _ frontend.ReleaseChoiceSource = surfaceEditions{}

// ReleaseChoices is used by Plex's detail version menu and release endpoint.
func (s surfaceEditions) ReleaseChoices(ctx context.Context, req core.ResolveRequest, live bool) ([]core.ReleaseVariant, error) {
	if s.app == nil {
		return nil, nil
	}
	if req.Title != nil && req.Title.Key != 0 && !req.Title.Key.IsPluginKey() && s.app.isKindPlaybackKey(req.Title.Key) {
		vctx := ctx
		if s.surface != "" {
			vctx = core.WithLiveApp(vctx, s.surface)
		}
		vctx = core.WithKindStereoPolicy(vctx, core.KindStereoPolicy{Client: req.Client})
		return s.app.pluginKindVersions(vctx, req.User, req.Title.Key)
	}
	if s.app.resolver == nil {
		return nil, nil
	}
	req.User = s.app.withEffectiveLanguages(ctx, req.User)
	versions, err := s.app.resolver.ReleaseChoices(ctx, req, live)
	if err == nil && s.app.playback != nil {
		versions = s.app.playback.WithCachedVariantInfo(ctx, req.User, req.Title, versions)
	}
	return versions, err
}

func (s surfaceEditions) CheckReleaseChoice(ctx context.Context, req core.ResolveRequest, release core.Release, actual core.MediaInfo) error {
	if s.app == nil || s.app.resolver == nil {
		return core.ErrVersionUnavailable
	}
	req.User = s.app.withEffectiveLanguages(ctx, req.User)
	return s.app.resolver.CheckReleaseChoice(ctx, req, release, actual)
}

func (s surfaceEditions) LookupReleaseChoice(ctx context.Context, key core.RatingKey, id string) (core.Release, bool) {
	if rel, ok := s.lookupRecentRelease(key, id); ok {
		return rel, true
	}
	if s.app != nil && s.app.availability != nil {
		return s.app.availability.Candidate(ctx, key, id)
	}
	return core.Release{}, false
}

func (s surfaceEditions) lookupRecentRelease(key core.RatingKey, id string) (core.Release, bool) {
	if s.app == nil || s.app.resolver == nil {
		return core.Release{}, false
	}
	rel, item, ok := s.app.resolver.LookupReleaseMeta(id)
	return rel, ok && key == item
}

// DownloadVersionFacts uses the local version menu and verified probe cache.
func (s surfaceEditions) DownloadVersionFacts(ctx context.Context, req core.ResolveRequest) ([]core.ReleaseVariant, error) {
	var variants []core.ReleaseVariant
	var err error
	if req.Title.Key.IsPluginKey() && s.app.pluginsRT != nil && s.app.pluginsRT.kindResolver != nil {
		ctx = core.WithKindStereoPolicy(ctx, core.KindStereoPolicy{Client: req.Client})
		variants, err = s.app.pluginsRT.kindResolver.KindVersions(ctx, req.User, req.Title.Key, kindAccept, false)
	} else {
		variants, err = s.VersionSlots(ctx, req, core.MaxVariants, false)
	}
	if err == nil && s.app.playback != nil {
		variants = s.app.playback.WithCachedVariantInfo(ctx, req.User, req.Title, variants)
	}
	return variants, err
}
