package silo

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
)

// issueRelease names the release a row's handle is minted for: the concrete
// representative behind a populated slot (explicit or Auto), else the row's
// own ID (concrete release, logical Auto, or placeholder slot).
func issueRelease(version frontend.Version) string {
	if version.Representative != "" &&
		!frontend.IsExplicitVersionSlotSelector(version.Representative) && !frontend.IsAutoVersionSelector(version.Representative) {
		return version.Representative
	}
	return version.ID
}

// listedSourceVersions reads the catalogue versions for one item without
// opening a source or asking a provider to resolve one.
func (i *instance) listedSourceVersions(r *http.Request, scope frontend.VersionScope, detail frontend.ItemDetail) ([]frontend.Version, error) {
	versions := selectableVersions(detail.Versions)
	if len(versions) == 0 && !detail.Title.Key.IsPluginKey() && i.host.Editions != nil {
		listed, err := i.host.Editions.Editions(r.Context(), scope.Viewer, scope.Device, detail.Title.Key)
		if err != nil {
			return nil, err
		}
		versions = selectableVersions(listed)
	}
	return versions, nil
}

func selectableVersions(versions []frontend.Version) []frontend.Version {
	out := make([]frontend.Version, 0, len(versions))
	for _, version := range versions {
		if version.ID != "" {
			out = append(out, version)
		}
	}
	return out
}

// Browse lists authorized version selectors only. Opening a leaf source
// belongs to playback. A catalog item never plans or probes; watch and the
// versions list do when the catalogue has no probed copy.
func (i *instance) sourceVersions(r *http.Request, scope frontend.VersionScope, detail frontend.ItemDetail, listed ...[]frontend.Version) ([]frontend.Version, []frontend.SourceOffer, error) {
	// Existing Silo clients decode file IDs as integers. Only clients that
	// can return the complete string opt into the write-free format.
	if r.Header.Get("X-Silo-Source-Offers") != "token-v1" {
		r = r.WithContext(frontend.WithLegacySourceOffers(r.Context()))
	}
	if i.host.SourceOffers == nil {
		return nil, nil, frontend.ErrSourceGone
	}
	var versions []frontend.Version
	if len(listed) > 0 {
		versions = listed[0]
	} else {
		var err error
		versions, err = i.listedSourceVersions(r, scope, detail)
		if err != nil {
			return nil, nil, err
		}
	}
	// Explicit live version picker requests (?live=1) must keep concrete
	// alternates so viewers can switch away from a broken or unwanted override.
	isLiveVersions := strings.HasSuffix(r.URL.Path, "/versions") && r.URL.Query().Get("live") == "1"
	if !isLiveVersions {
		if overrides, ok := i.host.Editions.(interface {
			SourceOverrideID(frontend.ResolveRequest) string
		}); ok &&
			overrides.SourceOverrideID(frontend.ResolveRequest{Title: &detail.Title, User: scope.Viewer, Client: scope.Caps}) != "" {
			// Silo sends a file ID even for Auto and ranks the listed files on
			// the device. Offer the logical Auto ID so normal Play uses the
			// configured override and any fallback is decided by the resolver.
			versions = []frontend.Version{{ID: frontend.KindAutoVersionID, Name: "Auto", Media: frontend.MediaInfo{Estimated: true}}}
		}
	}
	// A plugin library item has no catalogue editions and no detail source:
	// the broker plans it only through a version handle from its own menu.
	if len(versions) == 0 && detail.Title.Key.IsPluginKey() {
		return i.pluginVersions(r, scope, detail)
	}
	if len(versions) > 128 {
		return nil, nil, frontend.ErrSourceGone
	}
	// A background menu refresh can remove a selector between issuing its
	// version handle and authorizing the source offers. Recheck the original
	// candidates once so a stale selector does not discard the valid ones.
	for attempt := 0; ; attempt++ {
		got, offers, err := i.issueListedSourceOffers(r, scope, detail.Title.Key, versions)
		if errors.Is(err, frontend.ErrNotFound) && attempt == 0 {
			continue
		}
		if err == nil && len(got) == 0 {
			versions, offers, err := i.probedVersion(r, scope, detail)
			if err != nil {
				return nil, nil, err
			}
			if offers == nil {
				return versions, offers, nil
			}
			v2, o2 := i.withBoundVersion(r, scope, detail, versions, offers)
			return v2, o2, nil
		}
		return got, offers, err
	}
}

func (i *instance) issueListedSourceOffers(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, versions []frontend.Version) ([]frontend.Version, []frontend.SourceOffer, error) {
	if source, ok := i.host.SourceOffers.(frontend.ListedSourceOffers); ok && len(versions) > 0 && scope.Protocol != "silo" {
		return source.IssueListedSourceOffers(r.Context(), scope, key, versions)
	}
	targets := make([]frontend.SourceOfferTarget, 0, len(versions))
	if len(versions) > 0 {
		issueIDs := make([]string, len(versions))
		for idx, version := range versions {
			issueIDs[idx] = issueRelease(version)
		}
		batch, ok := i.host.VersionHandles.(frontend.VersionHandleBatch)
		if !ok {
			return nil, nil, frontend.ErrSourceGone
		}
		ctx := frontend.WithQuietIdentity(r.Context())
		var handles map[string]string
		var err error
		if available, ok := batch.(frontend.AvailableVersionHandleBatch); ok {
			handles, err = available.IssueAvailable(ctx, scope, key, issueIDs)
			if errors.Is(err, frontend.ErrNotFound) {
				err = nil
			}
		} else if source, ok := i.host.VersionHandles.(frontend.AvailableVersionHandles); ok {
			handles, err = source.IssueAvailableVersions(ctx, scope, key, issueIDs)
			if errors.Is(err, frontend.ErrNotFound) {
				err = nil
			}
		} else {
			handles, err = batch.IssueBatch(ctx, scope, key, issueIDs)
			if errors.Is(err, frontend.ErrNotFound) {
				// Older hosts expose only the all-or-nothing batch.
				handles, err = map[string]string{}, nil
				for _, release := range issueIDs {
					if handle, e := i.host.VersionHandles.Issue(ctx, scope, key, release); e == nil && handle != "" {
						handles[release] = handle
					}
				}
			}
		}
		if err != nil {
			return nil, nil, err
		}
		// A populated row whose concrete representative is not issuable under
		// this listing's caps keeps its logical handle instead of dropping
		// the row: dropping slot0 Auto would silently promote the next slot to
		// the default pick. First Play then resolves logically and the start
		// response's concrete pin binds later restarts.
		for idx, version := range versions {
			if handles[issueIDs[idx]] == "" && issueIDs[idx] != version.ID {
				if handle, e := i.host.VersionHandles.Issue(r.Context(), scope, key, version.ID); e == nil && handle != "" {
					handles[version.ID] = handle
					issueIDs[idx] = version.ID
					// The row now opens by its logical selector, so it must
					// not keep advertising the dropped representative's
					// measured facts or digest identity.
					versions[idx].Representative = ""
					versions[idx].ReleaseID = ""
					versions[idx].Media.Estimated = true
				}
			}
		}
		kept := make([]frontend.Version, 0, len(versions))
		keptIDs := make([]string, 0, len(versions))
		for idx, version := range versions {
			if handles[issueIDs[idx]] == "" {
				continue
			}
			kept = append(kept, version)
			keptIDs = append(keptIDs, issueIDs[idx])
			target := frontend.SourceOfferTarget{Item: key, VersionHandle: handles[issueIDs[idx]], LogicalAuto: frontend.IsAutoVersionSelector(issueIDs[idx]), EstimatedAudio: frontend.EstimatedAudioLanguages(version.Media)}
			if version.ReleaseID != version.ID && !strings.HasPrefix(version.ReleaseID, frontend.VersionSelectorPrefix) {
				target.ListedRelease = version.ReleaseID
			}
			targets = append(targets, target)
		}
		versions = kept
		issueIDs = keptIDs
		// Remember the displayed representative behind each concrete handle
		// (as Vela/Jellyfin do) so Plan and MatchSession bind to the file the
		// row showed, even if the slot menu reranks before Play.
		if recorder, ok := i.host.VersionHandles.(frontend.VersionOfferRecorder); ok {
			for idx, version := range versions {
				if issueIDs[idx] != version.ID {
					recorder.RememberVersionOffer(scope, handles[issueIDs[idx]], frontend.ReleaseVariant{
						ID:      issueIDs[idx],
						Release: frontend.Release{ID: issueIDs[idx]},
						Info:    version.Media,
					})
				}
			}
		}
	}
	if len(targets) == 0 {
		return nil, nil, nil
	}
	offers, err := i.host.SourceOffers.IssueBatch(r.Context(), scope, targets)
	if err != nil {
		return nil, nil, err
	}
	if len(offers) != len(versions) {
		return nil, nil, frontend.ErrSourceGone
	}
	versions, offers = i.withBoundVersion(r, scope, frontend.ItemDetail{Title: frontend.Title{Key: key}}, versions, offers)
	return versions, offers, nil
}

// withBoundVersion guarantees an already-bound concrete file stays findable
// in a menu re-derived for a restart: when the caller names a file_id that
// resolves to a concrete release of this item but no listed row carries it
// (the menu reranked, or a source override projects only logical Auto),
// that exact row is appended with the facts the resolver currently has for
// it. It never substitutes another release, and a bound id that does not
// resolve to this item's concrete release adds nothing.
func (i *instance) withBoundVersion(r *http.Request, scope frontend.VersionScope, detail frontend.ItemDetail, versions []frontend.Version, offers []frontend.SourceOffer) ([]frontend.Version, []frontend.SourceOffer) {
	bound := r.URL.Query().Get("file_id")
	if bound == "" || i.host.SourceOffers == nil || i.host.VersionHandles == nil {
		return versions, offers
	}
	for _, offer := range offers {
		if offer.ID == bound {
			return versions, offers
		}
	}
	offer, err := i.host.SourceOffers.Resolve(r.Context(), scope, bound)
	if err != nil || offer.Target.Item != detail.Title.Key || offer.Target.VersionHandle == "" {
		return versions, offers
	}
	target, err := i.host.VersionHandles.Resolve(r.Context(), scope, offer.Target.VersionHandle)
	if err != nil || target.Item != detail.Title.Key || target.Release == "" ||
		frontend.IsAutoVersionSelector(target.Release) || frontend.IsExplicitVersionSlotSelector(target.Release) {
		return versions, offers
	}
	version := frontend.Version{ID: target.Release, Media: frontend.MediaInfo{Estimated: true}}
	if slots, ok := i.host.Editions.(frontend.VersionSlots); ok {
		title := detail.Title
		req := frontend.ResolveRequest{Title: &title, Client: scope.Caps, User: scope.Viewer}
		if variants, err := slots.VersionSlots(r.Context(), req, frontend.MaxVariants, true); err == nil {
			for _, variant := range variants {
				if variant.Release.ID == target.Release {
					version.Media, version.Name, version.Edition, version.DisplayFacts = variant.Info, variant.Label, variant.Edition, variant.DisplayFacts
					version.ReleaseID = variant.Release.ID
					version.Display = quality.VariantDisplay(variant, detail.Title.Type == "movie")
					break
				}
			}
		}
	}
	handle := offer.Target.VersionHandle
	if recorder, ok := i.host.VersionHandles.(frontend.VersionOfferRecorder); ok {
		recorder.RememberVersionOffer(scope, handle, frontend.ReleaseVariant{
			ID: target.Release, Release: frontend.Release{ID: target.Release}, Info: version.Media,
		})
	}
	return append(versions, version), append(offers, offer)
}

// detailOpensSource is an explicit file request. Catalog item browse stays on
// catalogue editions. Watch and the versions list each open one leaf, because
// playback needs that file id before the client can start.
func detailOpensSource(path string) bool {
	return strings.HasSuffix(path, "/versions") || strings.HasPrefix(path, "/api/v2/watch/")
}

// probedVersion opens one source for watch and the versions list. Item browse
// stays on catalogue data; a leaf open belongs to an explicit file request.
func (i *instance) probedVersion(r *http.Request, scope frontend.VersionScope, detail frontend.ItemDetail) ([]frontend.Version, []frontend.SourceOffer, error) {
	planner, ok := i.host.Sessions.(frontend.DetailPlanner)
	if i.host.SourceOffers == nil || !detailOpensSource(r.URL.Path) {
		return nil, nil, nil
	}
	if date := i.host.FutureRelease(r.Context(), detail.Title, time.Now()); !date.IsZero() {
		return nil, nil, &frontend.UnreleasedError{Title: detail.Title.Title, Date: date}
	}
	if !ok {
		return nil, nil, nil
	}
	plan, err := planner.DetailPlan(r.Context(), frontend.PlanRequest{
		Viewer:   scope.Viewer,
		Device:   scope.Device,
		Protocol: scope.Protocol,
		Item:     detail.Title.Key,
		Caps:     scope.Caps,
		Intent:   frontend.PlayIntent{Options: frontend.DecideOptions{DirectPlay: true, AudioStream: -1, SubtitleStream: -1}},
	})
	if err != nil {
		err = i.host.UnreleasedPlaybackError(r.Context(), frontend.ItemRequest{Viewer: scope.Viewer, Device: scope.Device, Key: detail.Title.Key}, time.Now(), err)
		if errors.Is(err, frontend.ErrUnreleased) {
			return nil, nil, err
		}
	}
	if err != nil || plan.DetailSource == "" || plan.ETag == "" {
		return nil, nil, nil
	}
	offers, err := i.host.SourceOffers.IssueBatch(r.Context(), scope, []frontend.SourceOfferTarget{{
		Item: detail.Title.Key, DetailSource: plan.DetailSource, ETag: plan.ETag,
	}})
	if err != nil {
		return nil, nil, err
	}
	if len(offers) != 1 {
		return nil, nil, frontend.ErrSourceGone
	}
	if detail.CanPlay == nil || *detail.CanPlay {
		plan.Media = frontend.ProjectSourceTracks(r.Context(), i.host.Subtitles, frontend.SourceTrackRequest{
			Access: frontend.SessionAccess{Viewer: scope.Viewer, Device: scope.Device, Protocol: scope.Protocol},
			Title:  &detail.Title, Media: plan.Media,
			ReleaseID: plan.ReleaseID, ReleaseName: plan.ReleaseName, SourceRevision: plan.ETag,
		})
	}
	release := frontend.Release{Name: plan.ReleaseName, Info: quality.VersionReleaseInfo(plan.ReleaseName)}
	display := quality.VariantDisplay(frontend.ReleaseVariant{Release: release, Info: plan.Media}, detail.Title.Type == "movie")
	return []frontend.Version{{ID: plan.DetailSource, Media: plan.Media, Display: display}}, offers, nil
}

// pluginVersions lists a plugin library item's own version menu (its Auto
// slot and the sources its resolver returned) as version-handle offers.
// Without it a plugin item fell through to probedVersion, whose detail-source
// offer the broker refuses for plugin keys, so no plugin item could play.
// The menu asks the plugin's resolver, so like probedVersion it runs only for
// watch and the versions list, never for item browse.
func (i *instance) pluginVersions(r *http.Request, scope frontend.VersionScope, detail frontend.ItemDetail) ([]frontend.Version, []frontend.SourceOffer, error) {
	if i.host.Editions == nil || i.host.VersionHandles == nil || i.host.SourceOffers == nil || !detailOpensSource(r.URL.Path) {
		return nil, nil, nil
	}
	batch, ok := i.host.VersionHandles.(frontend.VersionHandleBatch)
	if !ok {
		return nil, nil, nil
	}
	title := detail.Title
	// Watch and /versions are explicit playback/version requests: clear
	// LocalResponse and tag IndexerPurposePlayback so cold plugin items invoke
	// /resolve instead of returning empty cache-only results.
	vctx := frontend.WithQuietIdentity(frontend.WithoutLocalResponse(frontend.WithIndexerPurpose(r.Context(), frontend.IndexerPurposePlayback)))
	req := frontend.ResolveRequest{Title: &title, Client: scope.Caps, User: scope.Viewer}
	var (
		variants []frontend.ReleaseVariant
		err      error
	)
	if slots, ok := i.host.Editions.(frontend.VersionSlots); ok {
		variants, err = slots.VersionSlots(vctx, req, frontend.MaxVariants, true)
	} else {
		variants, err = i.host.Editions.Variants(vctx, req, frontend.MaxVariants)
	}
	if errors.As(err, new(*frontend.IndexersPausedError)) {
		return nil, nil, err
	}
	if err != nil || len(variants) == 0 {
		return nil, nil, nil
	}
	versions := make([]frontend.Version, 0, len(variants))
	releases := make([]string, 0, len(variants))
	seen := make(map[string]bool, len(variants))
	for _, variant := range variants {
		id := variant.ID
		if id == "" {
			id = variant.Release.ID
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		versions = append(versions, frontend.Version{ID: id, ReleaseID: variant.Release.ID, Name: variant.Label, Edition: variant.Edition, Media: variant.Info, Display: quality.VariantDisplay(variant, title.Type == "movie")})
		releases = append(releases, id)
	}
	if len(versions) == 0 {
		return nil, nil, nil
	}
	handles, err := batch.IssueBatch(vctx, scope, title.Key, releases)
	if err != nil {
		return nil, nil, nil
	}
	targets := make([]frontend.SourceOfferTarget, 0, len(versions))
	kept := versions[:0]
	for _, version := range versions {
		if handles[version.ID] == "" {
			continue
		}
		kept = append(kept, version)
		targets = append(targets, frontend.SourceOfferTarget{Item: title.Key, VersionHandle: handles[version.ID], EstimatedAudio: frontend.EstimatedAudioLanguages(version.Media)})
	}
	if len(targets) == 0 {
		return nil, nil, nil
	}
	offers, err := i.host.SourceOffers.IssueBatch(vctx, scope, targets)
	if err != nil || len(offers) != len(kept) {
		return nil, nil, nil
	}
	v2, o2 := i.withBoundVersion(r, scope, detail, kept, offers)
	return v2, o2, nil
}
