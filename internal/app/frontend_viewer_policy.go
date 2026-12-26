package app

import (
	"context"
	"database/sql"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

type surfaceViewerPolicy struct {
	app       *App
	stepAside *experience.StepAside
}

func (s surfaceViewerPolicy) SetMaxRating(ctx context.Context, actor *frontend.Viewer, rating string) error {
	if actor == nil || s.app == nil || s.app.users == nil {
		return core.ErrUnauthorized
	}
	v, err := s.app.users.ActiveUser(ctx, actor.ID)
	if err != nil || !experience.MaySetViewerRating(actor, v) {
		return core.ErrUnauthorized
	}
	return s.app.users.SetViewerMaxRating(ctx, v.ID, rating)
}

func (s surfaceViewerPolicy) Allowed(u *core.User, t *core.Title) bool {
	return s.ScheduledAllowedInContext(context.Background(), u, t)
}

func (s surfaceViewerPolicy) ScheduledAllowedInContext(ctx context.Context, u *core.User, t *core.Title) bool {
	if s.app == nil || s.app.safety == nil {
		return t != nil && !t.Adult
	}
	if t != nil && s.app.isPersonalLocalKey(t.Key) {
		return t.LibraryID > 0 && experience.SectionAllowed(u, int(t.LibraryID)) && s.app.safety.PolicyAllowedContext(ctx, u, t)
	}
	return s.app.safety.ScheduledAllowedInContext(ctx, u, t)
}

func (s surfaceViewerPolicy) AllowedInContext(ctx context.Context, u *core.User, t *core.Title) bool {
	if s.stepAside.HidesTitle(core.WithCatalogViewer(ctx, u), t) {
		return false
	}
	if s.app == nil || s.app.safety == nil {
		return t != nil && !t.Adult
	}
	if t != nil && s.app.isPersonalLocalKey(t.Key) {
		return t.LibraryID > 0 && experience.SectionAllowed(u, int(t.LibraryID)) && s.app.safety.PolicyAllowedContext(ctx, u, t)
	}
	if s.app.catalog != nil {
		if scope, scoped := core.LibraryVisibilityScope(ctx); scoped &&
			len(scope.CatalogueSources) == 1 &&
			(core.IsArrCatalogueSource(scope.CatalogueSources[0]) || core.IsLocalCatalogueSource(scope.CatalogueSources[0])) {
			return s.app.catalog.VisibleForLibraryContext(ctx, scope, u, t) && s.app.safety.PolicyAllowedContext(ctx, u, t)
		}
		return s.app.catalog.VisibleForViewerContext(ctx, u, t) && s.app.safety.PolicyAllowedContext(ctx, u, t)
	}
	return s.app.safety.ScheduledAllowedInContext(ctx, u, t)
}

// IndexedSeasonPolicy reports whether the uniform default can be applied in
// SQL. Policies with per-show exceptions also need the listing check.
func (s surfaceViewerPolicy) IndexedSeasonPolicy(ctx context.Context) (hideSpecials, exceptions bool) {
	sets := s.app.seasonRuleSets(ctx)
	for _, set := range sets {
		if set.lib.ID != core.LibraryShows || set.filter.HasSeasonRules() {
			return false, true
		}
		hideSpecials = !set.lib.ShowSpecials
	}
	return hideSpecials, false
}

// IndexedSeasonFilter translates catalogue library membership and season rules
// into the filter shared by the stored child count and page queries.
func (s surfaceViewerPolicy) IndexedSeasonFilter(ctx context.Context) (*core.IndexedSeasonFilter, bool, error) {
	return s.indexedSeasonFilter(ctx, false)
}

// IndexedSearchSeasonFilter retains order choices even without season rules:
// a presented season-number request still needs its provider coordinates.
func (s surfaceViewerPolicy) IndexedSearchSeasonFilter(ctx context.Context) (*core.IndexedSeasonFilter, bool, error) {
	return s.indexedSeasonFilter(ctx, true)
}

func (s surfaceViewerPolicy) indexedSeasonFilter(ctx context.Context, coordinateRequest bool) (*core.IndexedSeasonFilter, bool, error) {
	sets := s.app.seasonRuleSets(ctx)
	if !coordinateRequest && (len(sets) == 0 || len(sets) == 1 && sets[0].lib.ShowSpecials && !sets[0].filter.HasSeasonRules()) {
		return nil, false, nil
	}
	if s.app.catalog == nil {
		return nil, true, nil
	}
	filter := &core.IndexedSeasonFilter{ShowSpecials: len(sets) == 0 || sets[0].lib.ShowSpecials}
	for _, set := range sets {
		if !set.filter.HasSeasonRules() && !set.lib.ShowSpecialsSet {
			continue
		}
		lib := set.lib
		var entry core.IndexedSeasonLibrary
		if set.filter.HasSeasonRules() {
			entry.Rules = libraryfilter.SeasonRuleSpecs(lib.Rules)
		}
		if lib.ID != core.LibraryShows {
			// Use the same membership filter as seasonHider's parent probe.
			member, query, in := libraryProfileFilter(lib, &core.Title{Key: core.ShowKey(1), Type: core.TypeShow}, core.ShowKey(1))
			if !query && !in {
				continue
			}
			if query {
				entry.Membership = &member
			}
			if lib.ShowSpecialsSet {
				entry.ShowSpecials = &lib.ShowSpecials
			}
		}
		filter.Libraries = append(filter.Libraries, entry)
	}
	libraries, err := s.app.libraries.List(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, lib := range libraries {
		if lib.Source == core.LibraryPlugin || (lib.MediaType != core.TypeShow && (lib.MediaType != "" || lib.IsPluginBacked())) {
			continue
		}
		membership := libraryScopeFilter(lib, core.Filter{Type: core.TypeShow})
		membership.Type = core.TypeShow
		filter.OrderChoices = append(filter.OrderChoices, core.IndexedEpisodeOrderChoice{
			Membership: membership, LibraryID: lib.ID, Order: s.app.episodeOrderForLibrary(lib).LibraryDefault,
		})
	}
	return filter, false, nil
}

func (s surfaceViewerPolicy) FilterListed(ctx context.Context, titles []core.Title) []core.Title {
	return s.stepAside.FilterAvailable(ctx, s.app.withoutHiddenSeasons(ctx, titles))
}

func (s surfaceViewerPolicy) PrepareVisibilityEvidence(ctx context.Context, u *core.User, titles []core.Title) context.Context {
	if s.app == nil {
		return ctx
	}
	if s.app.safety != nil {
		ctx = s.app.safety.PrepareTitlePolicy(ctx, u, titles)
	}
	if s.app.catalog != nil {
		ctx = s.app.catalog.PrepareVisibilityEvidence(ctx, u, titles)
	}
	return ctx
}

func (s surfaceViewerPolicy) CollectionsExcludedByShareLabels(ctx context.Context, viewer *core.User, typ core.MediaType, ids []int64) (map[int64]bool, error) {
	if s.app == nil || s.app.safety == nil {
		return nil, nil
	}
	return s.app.safety.CollectionsExcludedByShareLabels(ctx, viewer, typ, ids)
}

func (s surfaceViewerPolicy) DiscoveryAllowed(u *core.User, t *core.Title) bool {
	return s.DiscoveryAllowedContext(context.Background(), u, t)
}

func (s surfaceViewerPolicy) DiscoveryAllowedContext(ctx context.Context, u *core.User, t *core.Title) bool {
	if s.app == nil || s.app.safety == nil {
		return t != nil && !t.Adult
	}
	if t != nil && s.app.isPersonalLocalKey(t.Key) {
		return t.LibraryID > 0 && experience.SectionAllowed(u, int(t.LibraryID)) && s.app.safety.PolicyAllowedContext(ctx, u, t)
	}
	return s.app.safety.DiscoveryAllowedContext(ctx, u, t)
}

func (s surfaceViewerPolicy) DiscoveryAllowedInLibrary(f core.Filter, u *core.User, t *core.Title) bool {
	return s.DiscoveryAllowedInLibraryContext(context.Background(), f, u, t)
}

func (s surfaceViewerPolicy) DiscoveryAllowedInLibraryContext(ctx context.Context, f core.Filter, u *core.User, t *core.Title) bool {
	if t != nil && s.app != nil && s.app.isPersonalLocalKey(t.Key) {
		return s.DiscoveryAllowedContext(ctx, u, t)
	}
	if s.app == nil || s.app.safety == nil || s.app.catalog == nil ||
		len(f.CatalogueSources) != 1 ||
		(!core.IsArrCatalogueSource(f.CatalogueSources[0]) && !core.IsLocalCatalogueSource(f.CatalogueSources[0])) {
		return s.DiscoveryAllowedContext(ctx, u, t)
	}
	return s.app.catalog.DiscoveryVisibleForLibraryContext(ctx, f, u, t) && s.app.safety.PolicyAllowedContext(ctx, u, t)
}

func (s surfaceViewerPolicy) TitleFacts(u *core.User) core.TitleFacts {
	if s.app == nil || s.app.safety == nil {
		return 0
	}
	return s.app.safety.TitleFacts(u)
}

func (s surfaceViewerPolicy) CanPlay(u *core.User, remote bool, now time.Time) bool {
	if s.app == nil || s.app.safety == nil {
		return u != nil
	}
	return s.app.safety.CanPlay(u, remote, now)
}

func (s surfaceViewerPolicy) PlaybackAccessError(u *core.User, remote bool, now time.Time) error {
	if u == nil {
		return core.PlaybackViewerMissing
	}
	if !s.CanPlay(u, remote, now) {
		return core.PlaybackRemoteDisabled
	}
	return nil
}

func (s surfaceViewerPolicy) ConfirmPlayback(ctx context.Context, u *core.User, remote bool, now time.Time) (*core.User, error) {
	if s.app == nil || s.app.safety == nil {
		return nil, core.ErrPolicyUnconfirmed
	}
	return s.app.safety.ConfirmPlayback(ctx, u, remote, now)
}

func (s surfaceViewerPolicy) DownloadTranscodingDisabled(u *core.User) bool {
	return s.app != nil && s.app.safety != nil && s.app.safety.DownloadTranscodingDisabled(u)
}

func (s surfaceViewerPolicy) DownloadAllowance(u *core.User) core.DownloadAllowance {
	if s.app == nil || s.app.safety == nil {
		return core.DownloadAllowance{}
	}
	return s.app.safety.DownloadAllowance(u)
}

func (s surfaceViewerPolicy) AdmitDownload(ctx context.Context, u *core.User, key core.RatingKey, estimatedBytes int64) core.DownloadLimitDecision {
	if s.app == nil || s.app.safety == nil {
		return core.DownloadLimitDecision{Allowed: true}
	}
	return s.app.safety.AdmitDownload(ctx, u, key, estimatedBytes)
}

func (s surfaceViewerPolicy) OfflineDownloadReceipt(ctx context.Context, u *core.User, receipt string) (core.OfflineDownloadBinding, error) {
	if s.app == nil || s.app.safety == nil {
		return core.OfflineDownloadBinding{}, core.ErrNotAvailable
	}
	return s.app.safety.OfflineDownloadReceipt(ctx, u, receipt)
}

func (s surfaceViewerPolicy) AdmitOfflineDownload(ctx context.Context, u *core.User, key core.RatingKey, receipt string, binding core.OfflineDownloadBinding, expectedETag string, bytes int64) (core.DownloadLimitDecision, error) {
	if s.app == nil || s.app.safety == nil {
		return core.DownloadLimitDecision{}, core.ErrNotAvailable
	}
	return s.app.safety.AdmitOfflineDownload(ctx, u, key, receipt, binding, expectedETag, bytes)
}

func (s surfaceViewerPolicy) RemainingDailyDownloads(ctx context.Context, u *core.User) (int, int, bool) {
	if s.app == nil || s.app.safety == nil {
		return 0, 0, false
	}
	return s.app.safety.RemainingDailyDownloads(ctx, u)
}
func (s surfaceViewerPolicy) ReconcileDownloadBytes(ctx context.Context, u *core.User, key core.RatingKey, booking core.DownloadBooking, actualBytes int64) core.DownloadLimitDecision {
	if s.app == nil || s.app.safety == nil {
		return core.DownloadLimitDecision{Allowed: true}
	}
	return s.app.safety.ReconcileDownloadBytes(ctx, u, key, booking, actualBytes)
}

func (s surfaceViewerPolicy) RecordDownloadBytes(ctx context.Context, u *core.User, key core.RatingKey, booking core.DownloadBooking, bytes int64) {
	if s.app != nil && s.app.safety != nil {
		s.app.safety.RecordDownloadBytes(ctx, u, key, booking, bytes)
	}
}

func (s surfaceViewerPolicy) ReleaseDownloadReservation(ctx context.Context, u *core.User, key core.RatingKey, booking core.DownloadBooking) {
	if s.app != nil && s.app.safety != nil {
		s.app.safety.ReleaseDownloadReservation(ctx, u, key, booking)
	}
}

func (s surfaceViewerPolicy) VideoTranscodingDisabled(u *core.User) bool {
	return s.app != nil && s.app.safety != nil && s.app.safety.VideoTranscodingDisabled(u)
}

func (s surfaceViewerPolicy) BitrateLimit(u *core.User) int {
	if s.app == nil || s.app.safety == nil {
		return 0
	}
	return s.app.safety.BitrateLimit(u)
}

func (s surfaceViewerPolicy) Restricted(u *core.User) bool {
	if s.app == nil || s.app.safety == nil {
		return u == nil || u.MaxContentRating != "" || len(u.AllowedLibraries) > 0
	}
	return s.app.safety.Restricted(u)
}

func (s surfaceViewerPolicy) UserPolicy(u *core.User) *core.User {
	if s.app == nil || s.app.safety == nil {
		return u
	}
	return s.app.safety.UserPolicy(u)
}

func (s surfaceViewerPolicy) AllowDownloads(u *core.User) bool {
	if s.app == nil || s.app.safety == nil {
		return u != nil && u.IsOwner
	}
	return s.app.safety.AllowDownloads(u)
}

func (s surfaceViewerPolicy) BrowseExcludedKeys(ctx context.Context, u *core.User) ([]core.RatingKey, error) {
	if s.app == nil || s.app.state == nil || u == nil {
		return nil, nil
	}
	return s.app.state.HiddenRecordingCopies(ctx, u.ID)
}

func (s surfaceViewerPolicy) BrowseBlocks(u *core.User) ([]string, []string) {
	if s.app == nil || s.app.safety == nil {
		return nil, nil
	}
	return s.app.safety.BrowseBlocks(u)
}

func (s surfaceViewerPolicy) PluginTitlesHidden(u *core.User) bool {
	return s.app.safety != nil && len(s.app.safety.ForUser(u).AllowedTags) > 0
}

func (s surfaceViewerPolicy) BrowseShareFilter(u *core.User, typ core.MediaType) core.Filter {
	if s.app == nil || s.app.safety == nil {
		return core.Filter{}
	}
	return s.app.safety.BrowseShareFilter(u, typ)
}

var (
	_ frontend.ViewerPolicy               = surfaceViewerPolicy{}
	_ frontend.ReleaseChoicePolicy        = surfaceViewerPolicy{}
	_ frontend.PlaybackAccessPolicy       = surfaceViewerPolicy{}
	_ frontend.PlaybackConfirmationPolicy = surfaceViewerPolicy{}
	_ frontend.BitrateAccessPolicy        = surfaceViewerPolicy{}
	_ frontend.ArtworkAccessPolicy        = surfaceViewerPolicy{}
	_ frontend.UserPolicySource           = surfaceViewerPolicy{}
	_ frontend.DownloadAccessPolicy       = surfaceViewerPolicy{}
	_ frontend.DownloadLimitPolicy        = surfaceViewerPolicy{}
	_ frontend.BrowseBlocksPolicy         = surfaceViewerPolicy{}
	_ frontend.BrowseShareFilterPolicy    = surfaceViewerPolicy{}
	_ frontend.ListingPolicy              = surfaceViewerPolicy{}
)

func (s surfaceViewerPolicy) CanChooseRelease(u *core.User) bool {
	return s.app != nil && s.app.safety != nil && s.app.safety.CanChooseRelease(u)
}

func (s surfaceViewerPolicy) ReservePreparedDownload(ctx context.Context, tx *sql.Tx, u *core.User, key core.RatingKey, id string, bytes int64, finish bool) (core.DownloadLimitDecision, error) {
	if s.app == nil || s.app.safety == nil {
		return core.DownloadLimitDecision{}, core.ErrNotAvailable
	}
	return s.app.safety.ReservePreparedDownload(ctx, tx, u, key, id, bytes, finish)
}

func (s surfaceViewerPolicy) PluginTitleCataloguePolicy(u *core.User) libraryfilter.PluginTitlePolicy {
	if s.app == nil || s.app.catalog == nil || s.app.safety == nil {
		return libraryfilter.PluginTitlePolicy{}
	}
	policy := s.app.catalog.PluginTitleCataloguePolicy(u)
	policy.UseOwnerTags, policy.UseOwnerCollectionLabels = s.app.safety.LabelSources()
	return policy
}
