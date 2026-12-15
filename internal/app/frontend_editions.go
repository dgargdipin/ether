package app

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// surfaceEditions exposes probed local copies and release variants.
type surfaceEditions struct {
	app     *App
	surface string
}

func (s surfaceEditions) Editions(ctx context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) ([]frontend.Version, error) {
	if !localEditionsEnabled || s.app == nil {
		return nil, nil
	}
	title, err := s.app.catalog.CachedGet(ctx, key)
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

func (s surfaceEditions) EditionsMany(ctx context.Context, _ *core.Viewer, _ core.Device, keys []core.RatingKey) (map[core.RatingKey][]frontend.Version, error) {
	out := map[core.RatingKey][]frontend.Version{}
	if !localEditionsEnabled || s.app == nil || s.app.catalog == nil || len(keys) == 0 {
		return out, nil
	}
	titles, err := s.app.catalog.CachedGetMany(ctx, keys)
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
	if req.PlayedRelease == "" && s.app.playback != nil && req.User != nil && req.User.ID > 0 && req.Title != nil {
		if _, played, sel, ok := s.app.playback.ResumedVersionForTitle(ctx, req.User, req.Title, req.Client); ok {
			req.PlayedRelease = played.ID
			req.PlayedSelector = sel
			relCopy := played
			req.PlayedReleaseRecord = &relCopy
			req.ResumePlayback = s.app.playback.ResumeInProgress(ctx, req.User.ID, req.Title.Key)
		}
	}
	req.StepAside = s.stepAsideHolds(req.Client.Protocol, req.Title)
	variants, err := s.app.resolver.Variants(ctx, req, max)
	if err == nil && s.app.playback != nil {
		variants = s.app.playback.WithCachedVariantInfo(ctx, req.User, req.Title, variants)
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

func (s surfaceEditions) EstimateReleaseMedia(t *core.Title, rel core.Release, wanted []string) core.MediaInfo {
	if s.app == nil || s.app.resolver == nil {
		return core.MediaInfo{}
	}
	return s.app.resolver.EstimateReleaseMedia(t, rel, wanted)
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
	if labels {
		req.User = s.app.withEffectiveLanguages(ctx, req.User)
		if req.PlayedRelease == "" && s.app.playback != nil && req.User != nil && req.User.ID > 0 && req.Title != nil {
			if _, played, sel, ok := s.app.playback.ResumedVersionForTitle(ctx, req.User, req.Title, req.Client); ok {
				req.PlayedRelease = played.ID
				req.PlayedSelector = sel
				relCopy := played
				req.PlayedReleaseRecord = &relCopy
				req.ResumePlayback = s.app.playback.ResumeInProgress(ctx, req.User.ID, req.Title.Key)
			}
		}
	}
	req.StepAside = s.stepAsideHolds(req.Client.Protocol, req.Title)
	versions, err := s.app.resolver.VersionSlots(ctx, req, max, labels)
	if err == nil && labels && s.app.playback != nil {
		versions = s.app.playback.WithCachedVariantInfo(ctx, req.User, req.Title, versions)
	}
	if labels {
		s.app.projectVersionAudio(ctx, req, versions)
	}
	return versions, err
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
		return s.app.pluginKindVersions(vctx, req.User, req.Title.Key)
	}
	if s.app.resolver == nil {
		return nil, nil
	}
	req.User = s.app.withEffectiveLanguages(ctx, req.User)
	return s.app.resolver.ReleaseChoices(ctx, req, live)
}

func (s surfaceEditions) CheckReleaseChoice(ctx context.Context, req core.ResolveRequest, release core.Release, actual core.MediaInfo) error {
	if s.app == nil || s.app.resolver == nil {
		return core.ErrVersionUnavailable
	}
	req.User = s.app.withEffectiveLanguages(ctx, req.User)
	return s.app.resolver.CheckReleaseChoice(ctx, req, release, actual)
}

func (s surfaceEditions) LookupReleaseChoice(key core.RatingKey, id string) (core.Release, bool) {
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
		variants, err = s.app.pluginsRT.kindResolver.KindVersions(ctx, req.User, req.Title.Key, kindAccept, false)
	} else {
		variants, err = s.VersionSlots(ctx, req, core.MaxVariants, false)
	}
	if err == nil && s.app.playback != nil {
		variants = s.app.playback.WithCachedVariantInfo(ctx, req.User, req.Title, variants)
	}
	return variants, err
}
