// Package frontendtest supplies configurable fakes for protocol implementations.
package frontendtest

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
)

// Experience implements frontend.Experience with optional function hooks.
type Experience struct {
	CollectionsFunc          func(context.Context, *core.Viewer, core.Device, frontend.CollectionQuery) (frontend.CollectionPage, error)
	NotInterestedFunc        func(context.Context, *core.Viewer, core.Device, frontend.PageQuery) (frontend.NotInterestedPage, error)
	NotInterestedItemFunc    func(context.Context, *core.Viewer, core.Device, core.RatingKey) (frontend.NotInterestedEntry, error)
	ResolveExternalFunc      func(context.Context, *core.Viewer, core.Device, frontend.ExternalRequest) (core.RatingKey, error)
	ResolveEventSubjectFunc  func(context.Context, *core.Viewer, core.Device, frontend.FavoriteRef) (frontend.ResolvedEventSubject, error)
	SetNotInterestedFunc     func(context.Context, *core.Viewer, core.RatingKey, bool) error
	NamedFacetIDsFunc        func(context.Context, *core.Viewer, core.Device, core.RatingKey, string, []string) (map[string]string, error)
	PersonFacetIDsFunc       func(context.Context, *core.Viewer, core.Device, core.RatingKey, []int64) (map[int64]string, error)
	ResolveFacetFunc         func(context.Context, *core.Viewer, core.Device, string, string, string) (core.FacetValue, error)
	SetLikesFunc             func(context.Context, *core.Viewer, core.RatingKey, *bool) error
	SetEntityFavoriteFunc    func(context.Context, *core.Viewer, frontend.FavoriteRef, bool) error
	EntityFavoritesFunc      func(context.Context, *core.Viewer, []frontend.FavoriteRef) (map[frontend.FavoriteRef]bool, error)
	SimilarFunc              func(context.Context, *core.Viewer, core.Device, core.RatingKey, frontend.ItemQuery) (frontend.SearchPage, error)
	AncestorsFunc            func(context.Context, *core.Viewer, core.Device, core.RatingKey) ([]core.Title, error)
	FacetsFunc               func(context.Context, *core.Viewer, core.Device, string, string) ([]core.FacetValue, error)
	LibraryItemsFunc         func(context.Context, *core.Viewer, core.Device, string, frontend.ItemQuery) (core.Page, error)
	LibraryCountFunc         func(context.Context, *core.Viewer, string) (int, error)
	SetPlayedFunc            func(context.Context, *core.Viewer, core.RatingKey) error
	SetUnplayedFunc          func(context.Context, *core.Viewer, core.RatingKey) error
	SetWatchlistFunc         func(context.Context, *core.Viewer, core.RatingKey, bool) error
	SetFavoriteFunc          func(context.Context, *core.Viewer, core.RatingKey, bool) error
	SetRatingFunc            func(context.Context, *core.Viewer, core.RatingKey, float64) error
	RemoveFromContinueFunc   func(context.Context, *core.Viewer, core.RatingKey) error
	ReportRowInteractionFunc func(context.Context, frontend.RowInteraction) error
	PublishedViewsFunc       func(context.Context) ([]frontend.View, error)
	ViewsFunc                func(context.Context, *core.Viewer) ([]frontend.View, error)
	RowsFunc                 func(context.Context, frontend.RowRequest) ([]frontend.Row, error)
	ItemFunc                 func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error)
	ItemArtworkFunc          func(context.Context, *core.Viewer, core.Device, core.RatingKey) ([]frontend.Image, bool, error)
	ChildrenFunc             func(context.Context, *core.Viewer, core.Device, core.RatingKey, frontend.ItemQuery) (core.Page, error)
	SearchFunc               func(context.Context, *core.Viewer, core.Device, string, frontend.ItemQuery) (frontend.SearchPage, error)
	UserDataFunc             func(context.Context, *core.Viewer, []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error)
}

func (f Experience) ResolveExternal(c context.Context, v *core.Viewer, d core.Device, r frontend.ExternalRequest) (core.RatingKey, error) {
	if f.ResolveExternalFunc != nil {
		return f.ResolveExternalFunc(c, v, d, r)
	}
	return 0, core.ErrNotFound
}
func (f Experience) Collections(c context.Context, v *core.Viewer, d core.Device, q frontend.CollectionQuery) (frontend.CollectionPage, error) {
	if f.CollectionsFunc != nil {
		return f.CollectionsFunc(c, v, d, q)
	}
	return frontend.CollectionPage{}, nil
}
func (f Experience) NotInterested(c context.Context, v *core.Viewer, d core.Device, q frontend.PageQuery) (frontend.NotInterestedPage, error) {
	if f.NotInterestedFunc != nil {
		return f.NotInterestedFunc(c, v, d, q)
	}
	return frontend.NotInterestedPage{}, nil
}
func (f Experience) NotInterestedItem(c context.Context, v *core.Viewer, d core.Device, k core.RatingKey) (frontend.NotInterestedEntry, error) {
	if f.NotInterestedItemFunc != nil {
		return f.NotInterestedItemFunc(c, v, d, k)
	}
	return frontend.NotInterestedEntry{}, core.ErrNotFound
}
func (f Experience) PublishedViews(c context.Context) ([]frontend.View, error) {
	if f.PublishedViewsFunc != nil {
		return f.PublishedViewsFunc(c)
	}
	return nil, nil
}
func (f Experience) Views(c context.Context, v *core.Viewer) ([]frontend.View, error) {
	if f.ViewsFunc != nil {
		return f.ViewsFunc(c, v)
	}
	return nil, nil
}
func (f Experience) Rows(c context.Context, r frontend.RowRequest) ([]frontend.Row, error) {
	if f.RowsFunc != nil {
		return f.RowsFunc(c, r)
	}
	return nil, nil
}
func (f Experience) Item(c context.Context, r frontend.ItemRequest) (frontend.ItemDetail, error) {
	if f.ItemFunc != nil {
		return f.ItemFunc(c, r)
	}
	return frontend.ItemDetail{}, nil
}
func (f Experience) ItemArtwork(c context.Context, v *core.Viewer, d core.Device, k core.RatingKey) ([]frontend.Image, bool, error) {
	if f.ItemArtworkFunc != nil {
		return f.ItemArtworkFunc(c, v, d, k)
	}
	detail, err := f.Item(c, frontend.ItemRequest{Viewer: v, Device: d, Key: k})
	return detail.Images, detail.ImagesAuthoritative, err
}
func (f Experience) Children(c context.Context, v *core.Viewer, d core.Device, k core.RatingKey, q frontend.ItemQuery) (core.Page, error) {
	if f.ChildrenFunc != nil {
		return f.ChildrenFunc(c, v, d, k, q)
	}
	return core.Page{}, nil
}
func (f Experience) Similar(c context.Context, v *core.Viewer, d core.Device, k core.RatingKey, q frontend.ItemQuery) (frontend.SearchPage, error) {
	if f.SimilarFunc != nil {
		return f.SimilarFunc(c, v, d, k, q)
	}
	return frontend.SearchPage{}, nil
}
func (f Experience) Ancestors(c context.Context, v *core.Viewer, d core.Device, k core.RatingKey) ([]core.Title, error) {
	if f.AncestorsFunc != nil {
		return f.AncestorsFunc(c, v, d, k)
	}
	return nil, nil
}
func (f Experience) ResolveFacet(c context.Context, v *core.Viewer, d core.Device, view, kind, id string) (core.FacetValue, error) {
	if f.ResolveFacetFunc != nil {
		return f.ResolveFacetFunc(c, v, d, view, kind, id)
	}
	return core.FacetValue{}, nil
}
func (f Experience) NamedFacetIDs(c context.Context, v *core.Viewer, d core.Device, key core.RatingKey, kind string, names []string) (map[string]string, error) {
	if f.NamedFacetIDsFunc != nil {
		return f.NamedFacetIDsFunc(c, v, d, key, kind, names)
	}
	return nil, nil
}
func (f Experience) PersonFacetIDs(c context.Context, v *core.Viewer, d core.Device, key core.RatingKey, ids []int64) (map[int64]string, error) {
	if f.PersonFacetIDsFunc != nil {
		return f.PersonFacetIDsFunc(c, v, d, key, ids)
	}
	return nil, nil
}
func (f Experience) Facets(c context.Context, v *core.Viewer, d core.Device, id, name string) ([]core.FacetValue, error) {
	if f.FacetsFunc != nil {
		return f.FacetsFunc(c, v, d, id, name)
	}
	return nil, nil
}
func (f Experience) LibraryCount(c context.Context, v *core.Viewer, id string) (int, error) {
	if f.LibraryCountFunc != nil {
		return f.LibraryCountFunc(c, v, id)
	}
	return 0, context.Canceled
}
func (f Experience) LibraryItems(c context.Context, v *core.Viewer, d core.Device, id string, q frontend.ItemQuery) (core.Page, error) {
	if f.LibraryItemsFunc != nil {
		return f.LibraryItemsFunc(c, v, d, id, q)
	}
	return core.Page{}, nil
}
func (f Experience) Search(c context.Context, v *core.Viewer, d core.Device, s string, q frontend.ItemQuery) (frontend.SearchPage, error) {
	if f.SearchFunc != nil {
		return f.SearchFunc(c, v, d, s, q)
	}
	return frontend.SearchPage{}, nil
}
func (f Experience) UserData(c context.Context, v *core.Viewer, k []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	if f.UserDataFunc != nil {
		return f.UserDataFunc(c, v, k)
	}
	return nil, nil
}

func (f Experience) ReportRowInteraction(c context.Context, interaction frontend.RowInteraction) error {
	if f.ReportRowInteractionFunc != nil {
		return f.ReportRowInteractionFunc(c, interaction)
	}
	return nil
}

var _ frontend.RowInteractionReporter = Experience{}

func (f Experience) SetPlayed(c context.Context, v *core.Viewer, k core.RatingKey) error {
	if f.SetPlayedFunc != nil {
		return f.SetPlayedFunc(c, v, k)
	}
	return nil
}
func (f Experience) SetUnplayed(c context.Context, v *core.Viewer, k core.RatingKey) error {
	if f.SetUnplayedFunc != nil {
		return f.SetUnplayedFunc(c, v, k)
	}
	return nil
}
func (f Experience) SetNotInterested(c context.Context, v *core.Viewer, k core.RatingKey, on bool) error {
	if f.SetNotInterestedFunc != nil {
		return f.SetNotInterestedFunc(c, v, k, on)
	}
	return nil
}
func (f Experience) SetFavorite(c context.Context, v *core.Viewer, k core.RatingKey, on bool) error {
	if f.SetFavoriteFunc != nil {
		return f.SetFavoriteFunc(c, v, k, on)
	}
	return nil
}
func (f Experience) SetEntityFavorite(c context.Context, v *core.Viewer, ref frontend.FavoriteRef, on bool) error {
	if f.SetEntityFavoriteFunc != nil {
		return f.SetEntityFavoriteFunc(c, v, ref, on)
	}
	return nil
}
func (f Experience) ResolveEventSubject(c context.Context, v *core.Viewer, d core.Device, ref frontend.FavoriteRef) (frontend.ResolvedEventSubject, error) {
	if f.ResolveEventSubjectFunc != nil {
		return f.ResolveEventSubjectFunc(c, v, d, ref)
	}
	return frontend.ResolvedEventSubject{}, core.ErrNotFound
}
func (f Experience) EntityFavorites(c context.Context, v *core.Viewer, refs []frontend.FavoriteRef) (map[frontend.FavoriteRef]bool, error) {
	if f.EntityFavoritesFunc != nil {
		return f.EntityFavoritesFunc(c, v, refs)
	}
	return nil, nil
}
func (f Experience) SetLikes(c context.Context, v *core.Viewer, k core.RatingKey, likes *bool) error {
	if f.SetLikesFunc != nil {
		return f.SetLikesFunc(c, v, k, likes)
	}
	return nil
}
func (f Experience) SetRating(c context.Context, v *core.Viewer, k core.RatingKey, rating float64) error {
	if f.SetRatingFunc != nil {
		return f.SetRatingFunc(c, v, k, rating)
	}
	return nil
}
func (f Experience) RemoveFromContinue(c context.Context, v *core.Viewer, k core.RatingKey) error {
	if f.RemoveFromContinueFunc != nil {
		return f.RemoveFromContinueFunc(c, v, k)
	}
	return nil
}

// Sessions implements frontend.Sessions with optional function hooks.
type Sessions struct {
	PlanFunc               func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error)
	OpenFunc               func(context.Context, frontend.OpenRequest) (frontend.Session, error)
	StartStreamFunc        func(context.Context, frontend.SessionAccess, string, frontend.StreamRequest) (string, error)
	SubtitleURLFunc        func(context.Context, frontend.SessionAccess, string, int, string) (string, error)
	MarkersFunc            func(context.Context, frontend.SessionAccess, string) (frontend.SessionMarkers, error)
	ServeMediaFunc         func(http.ResponseWriter, *http.Request)
	ReportSampleFunc       func(context.Context, frontend.SessionAccess, string, frontend.ProgressSample) (frontend.ReportOutcome, error)
	KeepAliveFunc          func(context.Context, frontend.SessionAccess, string) error
	ReportFunc             func(context.Context, frontend.SessionAccess, string, frontend.Timeline) error
	ReportItemFunc         func(context.Context, frontend.SessionAccess, core.RatingKey, frontend.Timeline) error
	StopFunc               func(context.Context, frontend.SessionAccess, string) error
	CommandFunc            func(context.Context, *core.Viewer, string, frontend.Command) error
	UpdateCapabilitiesFunc func(context.Context, frontend.SessionAccess, frontend.SessionCapabilities) error
	CapabilitiesFunc       func(context.Context, frontend.SessionAccess) (frontend.SessionCapabilities, error)
	SessionsFunc           func(context.Context, frontend.SessionAccess) ([]frontend.Session, error)
	RecoverFunc            func(context.Context, string, string, time.Duration) error
	TranscodeForFunc       func(context.Context, string) (core.HLSSession, bool)
	EventsFunc             func(context.Context, frontend.EventScope) (<-chan frontend.Event, error)
}

func (f Sessions) Plan(c context.Context, r frontend.PlanRequest) (frontend.PlayPlan, error) {
	if f.PlanFunc != nil {
		return f.PlanFunc(c, r)
	}
	return frontend.PlayPlan{}, nil
}
func (f Sessions) Open(c context.Context, r frontend.OpenRequest) (frontend.Session, error) {
	if f.OpenFunc != nil {
		return f.OpenFunc(c, r)
	}
	return frontend.Session{}, nil
}
func (f Sessions) StartStream(c context.Context, a frontend.SessionAccess, id string, r frontend.StreamRequest) (string, error) {
	if f.StartStreamFunc != nil {
		return f.StartStreamFunc(c, a, id, r)
	}
	return "", nil
}
func (f Sessions) SubtitleURL(c context.Context, a frontend.SessionAccess, id string, index int, format string) (string, error) {
	if f.SubtitleURLFunc != nil {
		return f.SubtitleURLFunc(c, a, id, index, format)
	}
	return "", core.ErrNotAvailable
}
func (f Sessions) Markers(c context.Context, a frontend.SessionAccess, id string) (frontend.SessionMarkers, error) {
	if f.MarkersFunc != nil {
		return f.MarkersFunc(c, a, id)
	}
	return frontend.SessionMarkers{}, nil
}
func (f Sessions) ServeMedia(w http.ResponseWriter, r *http.Request) {
	if f.ServeMediaFunc != nil {
		f.ServeMediaFunc(w, r)
		return
	}
	http.NotFound(w, r)
}
func (f Sessions) KeepAlive(ctx context.Context, a frontend.SessionAccess, id string) error {
	if f.KeepAliveFunc != nil {
		return f.KeepAliveFunc(ctx, a, id)
	}
	return nil
}
func (f Sessions) Report(c context.Context, a frontend.SessionAccess, id string, t frontend.Timeline) error {
	if f.ReportFunc != nil {
		return f.ReportFunc(c, a, id, t)
	}
	return nil
}
func (f Sessions) ReportItemProgress(c context.Context, a frontend.SessionAccess, item core.RatingKey, t frontend.Timeline) error {
	if f.ReportItemFunc != nil {
		return f.ReportItemFunc(c, a, item, t)
	}
	return frontend.ErrNotAvailable
}
func (f Sessions) Stop(c context.Context, a frontend.SessionAccess, id string) error {
	if f.StopFunc != nil {
		return f.StopFunc(c, a, id)
	}
	return nil
}
func (f Sessions) Command(c context.Context, actor *core.Viewer, id string, cmd frontend.Command) error {
	if f.CommandFunc != nil {
		return f.CommandFunc(c, actor, id, cmd)
	}
	return nil
}
func (f Sessions) UpdateCapabilities(c context.Context, a frontend.SessionAccess, v frontend.SessionCapabilities) error {
	if f.UpdateCapabilitiesFunc != nil {
		return f.UpdateCapabilitiesFunc(c, a, v)
	}
	return nil
}
func (f Sessions) Capabilities(c context.Context, a frontend.SessionAccess) (frontend.SessionCapabilities, error) {
	if f.CapabilitiesFunc != nil {
		return f.CapabilitiesFunc(c, a)
	}
	return frontend.SessionCapabilities{}, nil
}
func (f Sessions) Sessions(c context.Context, a frontend.SessionAccess) ([]frontend.Session, error) {
	if f.SessionsFunc != nil {
		return f.SessionsFunc(c, a)
	}
	return nil, nil
}
func (f Sessions) Recover(c context.Context, id, url string, at time.Duration) error {
	if f.RecoverFunc != nil {
		return f.RecoverFunc(c, id, url, at)
	}
	return nil
}
func (f Sessions) TranscodeFor(c context.Context, id string) (core.HLSSession, bool) {
	if f.TranscodeForFunc != nil {
		return f.TranscodeForFunc(c, id)
	}
	return nil, false
}
func (f Sessions) Events(c context.Context, s frontend.EventScope) (<-chan frontend.Event, error) {
	if f.EventsFunc != nil {
		return f.EventsFunc(c, s)
	}
	ch := make(chan frontend.Event)
	close(ch)
	return ch, nil
}

func (f Experience) NewRecent(frontend.RecentOptions) frontend.Recent { return nil }
func (f Experience) NewDetailRelated(frontend.DetailRelatedOptions) frontend.DetailRelated {
	return nil
}
func (f Experience) NewEpisodeBatch(frontend.EpisodeBatchOptions) frontend.EpisodeBatch { return nil }
func (f Experience) NewContinueDeck(frontend.ContinueDeckOptions) frontend.ContinueDeck { return nil }
func (f Experience) NewContinue(frontend.ContinueOptions) frontend.Continue             { return nil }
func (f Experience) NewRowSelection(frontend.RowSelectionOptions) frontend.RowSelection { return nil }
func (f Experience) NewHomeSelection(frontend.HomeSelectionOptions) frontend.HomeSelection {
	return nil
}
func (f Experience) NewScopedCollection(frontend.ScopedCollectionOptions) frontend.ScopedCollection {
	return nil
}
func (f Experience) NewPlaylistSelection(frontend.PlaylistSelectionOptions) frontend.PlaylistSelection {
	return nil
}
func (f Experience) NewPostPlaySelection(frontend.PostPlaySelectionOptions) frontend.PostPlaySelection {
	return nil
}
func (f Experience) NewDiscoverySelection(frontend.DiscoverySelectionOptions) frontend.DiscoverySelection {
	return nil
}
func (f Experience) NewTrackPreferenceSelector(frontend.TrackPreferenceSelectorOptions) frontend.TrackPreferenceSelector {
	return nil
}
func (f Experience) SearchFor(frontend.SearchSources, frontend.Visibility, func(*core.User) bool) frontend.Search {
	return nil
}
func (f Experience) StatisticsDefaults(d frontend.Dashboard, r frontend.ResourceStatistics, _ func() time.Time) (frontend.Dashboard, frontend.ResourceStatistics) {
	return d, r
}
func (f Experience) MergeShareFilter(filter, _ core.Filter) (core.Filter, bool) {
	return filter, false
}
func (f Experience) ArrangeHome(_ context.Context, _ core.Recommender, _ *core.User, _ core.HubContext, _ string, rows []core.Hub, _ []core.NeutralHomeRow) ([]int, error) {
	idx := make([]int, len(rows))
	for i := range rows {
		idx[i] = i
	}
	return idx, nil
}
func (f Experience) DetailExtras(context.Context, frontend.ExtrasSource, *core.Title, string, map[int]bool) ([]frontend.ExtraClip, error) {
	return nil, nil
}
func (f Experience) DiscoverySearch(*frontend.DiscoveryFeatures) func(context.Context, *core.User, string, int) ([]core.Title, bool) {
	return nil
}
func (f Experience) FamiliarFrom(any) func(context.Context, *core.User, []core.RatingKey) map[core.RatingKey]int {
	return nil
}
func (f Experience) ContinueFilter(_ core.State, personal func(context.Context, *core.User, []core.Title) []core.Title) func(context.Context, *core.User, []core.Title) []core.Title {
	return personal
}
func (f Experience) SameDayUnavailable(context.Context, *core.Title, time.Time, func(context.Context, []core.Title) []core.Title, frontend.AvailabilitySource) bool {
	return false
}
func (f Experience) SeasonNextEpisode([]core.Title, map[core.RatingKey]core.WatchStatus, time.Time, func(*core.Title) bool) *core.Title {
	return nil
}
func (f Experience) ShowOnDeck([]core.Title, map[core.RatingKey]core.WatchStatus, func(*core.Title) bool) *core.Title {
	return nil
}
func (f Experience) RequestDatabaseObservation(context.Context) (int64, time.Duration) {
	return 0, 0
}
func (f Experience) PlaybackMarkerRanges(context.Context, frontend.MarkerRanges, core.RatingKey, core.MediaInfo) ([]frontend.MarkerRange, error) {
	return nil, nil
}
func (f Experience) CatalogSource() core.Catalog             { return nil }
func (f Experience) CollectionsSource() core.Collections     { return nil }
func (f Experience) StateSource() core.State                 { return nil }
func (f Experience) PlaylistsSource() core.Playlists         { return nil }
func (f Experience) RecommenderSource() core.Recommender     { return nil }
func (f Experience) VibeSearchSource() frontend.VibeSearcher { return nil }
func (f Experience) SearchSources() frontend.SearchSources   { return frontend.SearchSources{} }
func (f Experience) FavoriteShowsForFunc() func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error) {
	return nil
}
func (f Experience) FilterAvailableFunc() func(context.Context, []core.Title) []core.Title {
	return nil
}
func (f Experience) JudgedOnFactsFunc() func(context.Context) func(core.Title) bool { return nil }
func (f Experience) PrioritizeAvailableFunc() func(context.Context, []core.Title) []core.Title {
	return nil
}
func (f Experience) EpisodeOrderSource() frontend.EpisodeOrder      { return nil }
func (f Experience) DiscoveryFeatures() *frontend.DiscoveryFeatures { return nil }
func (f Experience) DashboardSource() frontend.Dashboard            { return nil }
func (f Experience) ResourcesSource() frontend.ResourceStatistics   { return nil }
func (f Experience) LibraryTitles() (string, string)                { return "", "" }
func (f Experience) HomeRevision(context.Context, *core.User) (frontend.HomeRevision, bool, error) {
	return frontend.HomeRevision{}, false, nil
}
func (f Experience) NoProviderWait(ctx context.Context) context.Context { return ctx }

var _ frontend.Experience = Experience{}
var _ frontend.Sessions = Sessions{}

// Identity implements a configurable surface-bound identity for protocol tests.
type Identity struct {
	IssueRefreshFunc           func(context.Context, string, core.Device) (string, error)
	RefreshFunc                func(context.Context, string, core.Device) (string, string, error)
	ResolveFunc                func(context.Context, string) (*core.Viewer, error)
	ResolveDeviceFunc          func(context.Context, string, core.Device) (*core.Viewer, time.Time, error)
	ViewerTimesFunc            func(context.Context, string, int64) (frontend.ViewerTimes, error)
	PublicViewersFunc          func(context.Context) ([]frontend.PublicViewer, error)
	SignInFunc                 func(context.Context, string, string, core.Device) (string, error)
	SignInWithPlexFunc         func(context.Context, string, core.Device) (string, error)
	AuthenticationFeaturesFunc func() frontend.AuthenticationFeatures
	InitiateFunc               func(context.Context, core.Device) (string, string, error)
	StatusFunc                 func(context.Context, string) (bool, error)
	DetailsFunc                func(context.Context, string) (frontend.QuickConnectDetails, error)
	PollFunc                   func(context.Context, string) (string, error)
	ApproveFunc                func(context.Context, *core.Viewer, string) error
	RevokeFunc                 func(context.Context, string) error
	SetupCompleteFunc          func() bool
}

func (f Identity) Resolve(ctx context.Context, credential string) (*core.Viewer, error) {
	if f.ResolveFunc != nil {
		return f.ResolveFunc(ctx, credential)
	}
	return nil, core.ErrUnauthorized
}
func (f Identity) ViewerTimes(ctx context.Context, credential string, viewerID int64) (frontend.ViewerTimes, error) {
	if f.ViewerTimesFunc != nil {
		return f.ViewerTimesFunc(ctx, credential, viewerID)
	}
	return frontend.ViewerTimes{}, frontend.ErrIdentityUnavailable
}
func (f Identity) ResolveDevice(ctx context.Context, credential string, device core.Device) (*core.Viewer, time.Time, error) {
	if f.ResolveDeviceFunc != nil {
		return f.ResolveDeviceFunc(ctx, credential, device)
	}
	return nil, time.Time{}, frontend.ErrIdentityUnavailable
}

// GrantDeviceIdentity opts a fake identity into the optional grant-device API.
type GrantDeviceIdentity struct {
	Identity
	ResolveGrantDeviceFunc func(context.Context, string, string) (*core.Viewer, core.Device, time.Time, error)
}

func (f GrantDeviceIdentity) ResolveGrantDevice(ctx context.Context, credential, claim string) (*core.Viewer, core.Device, time.Time, error) {
	if f.ResolveGrantDeviceFunc != nil {
		return f.ResolveGrantDeviceFunc(ctx, credential, claim)
	}
	return nil, core.Device{}, time.Time{}, frontend.ErrIdentityUnavailable
}
func (f Identity) PublicViewers(ctx context.Context) ([]frontend.PublicViewer, error) {
	if f.PublicViewersFunc != nil {
		return f.PublicViewersFunc(ctx)
	}
	return nil, nil
}
func (f Identity) SignIn(ctx context.Context, user, password string, d core.Device) (string, error) {
	if f.SignInFunc != nil {
		return f.SignInFunc(ctx, user, password, d)
	}
	return "", frontend.ErrIdentityUnavailable
}
func (f Identity) SignInWithPlex(ctx context.Context, token string, d core.Device) (string, error) {
	if f.SignInWithPlexFunc != nil {
		return f.SignInWithPlexFunc(ctx, token, d)
	}
	return "", frontend.ErrIdentityUnavailable
}
func (f Identity) AuthenticationFeatures() frontend.AuthenticationFeatures {
	if f.AuthenticationFeaturesFunc != nil {
		return f.AuthenticationFeaturesFunc()
	}
	return frontend.AuthenticationFeatures{}
}
func (f Identity) QuickConnectInitiate(ctx context.Context, d core.Device) (string, string, error) {
	if f.InitiateFunc != nil {
		return f.InitiateFunc(ctx, d)
	}
	return "", "", frontend.ErrIdentityUnavailable
}
func (f Identity) QuickConnectPoll(ctx context.Context, secret string) (string, error) {
	if f.PollFunc != nil {
		return f.PollFunc(ctx, secret)
	}
	return "", frontend.ErrIdentityUnavailable
}
func (f Identity) QuickConnectStatus(ctx context.Context, secret string) (bool, error) {
	if f.StatusFunc != nil {
		return f.StatusFunc(ctx, secret)
	}
	return false, frontend.ErrIdentityUnavailable
}
func (f Identity) QuickConnectDetails(ctx context.Context, secret string) (frontend.QuickConnectDetails, error) {
	if f.DetailsFunc != nil {
		return f.DetailsFunc(ctx, secret)
	}
	return frontend.QuickConnectDetails{}, frontend.ErrIdentityUnavailable
}
func (f Identity) QuickConnectApprove(ctx context.Context, viewer *core.Viewer, code string) error {
	if f.ApproveFunc != nil {
		return f.ApproveFunc(ctx, viewer, code)
	}
	return frontend.ErrIdentityUnavailable
}
func (f Identity) Revoke(ctx context.Context, grant string) error {
	if f.RevokeFunc != nil {
		return f.RevokeFunc(ctx, grant)
	}
	return frontend.ErrIdentityUnavailable
}
func (f Identity) SetupComplete() bool { return f.SetupCompleteFunc != nil && f.SetupCompleteFunc() }
func (f Identity) Accept(ctx context.Context, token string) (*core.Viewer, frontend.CredentialAcceptance, error) {
	u, err := f.Resolve(ctx, token)
	return u, frontend.CredentialAcceptance{}, err
}
func (f Identity) ReceiptCurrent(context.Context, frontend.CredentialAcceptance) error {
	return core.ErrUnauthorized
}
func (f Identity) IssueDelegation(context.Context, int64) (string, error) {
	return "", core.ErrUnauthorized
}
func (f Identity) ActiveUser(context.Context, int64) (*core.User, error) {
	return nil, frontend.ErrIdentityUnavailable
}
func (f Identity) Users(context.Context) ([]core.User, error) {
	return nil, nil
}

var _ frontend.SurfaceIdentity = Identity{}

// PlexHomeIdentity opts a fake identity into the optional Plex Home
// profile selection API.
type PlexHomeIdentity struct {
	Identity
	HouseholdProfilesFunc          func(context.Context, string) ([]frontend.HouseholdProfile, error)
	HouseholdProfilesForViewerFunc func(context.Context, *core.Viewer) ([]frontend.HouseholdProfile, error)
	SignInWithHouseholdProfileFunc func(context.Context, frontend.HouseholdProfileSignIn) (string, error)
	FetchHouseholdAvatarFunc       func(context.Context, frontend.HouseholdAvatarRequest) ([]byte, string, error)
}

func (f PlexHomeIdentity) HouseholdProfiles(ctx context.Context, token string) ([]frontend.HouseholdProfile, error) {
	if f.HouseholdProfilesFunc != nil {
		return f.HouseholdProfilesFunc(ctx, token)
	}
	return nil, frontend.ErrIdentityUnavailable
}
func (f PlexHomeIdentity) HouseholdProfilesForViewer(ctx context.Context, v *core.Viewer) ([]frontend.HouseholdProfile, error) {
	if f.HouseholdProfilesForViewerFunc != nil {
		return f.HouseholdProfilesForViewerFunc(ctx, v)
	}
	return nil, frontend.ErrIdentityUnavailable
}
func (f PlexHomeIdentity) SignInWithHouseholdProfile(ctx context.Context, req frontend.HouseholdProfileSignIn) (string, error) {
	if f.SignInWithHouseholdProfileFunc != nil {
		return f.SignInWithHouseholdProfileFunc(ctx, req)
	}
	return "", frontend.ErrIdentityUnavailable
}
func (f PlexHomeIdentity) FetchHouseholdAvatar(ctx context.Context, req frontend.HouseholdAvatarRequest) ([]byte, string, error) {
	if f.FetchHouseholdAvatarFunc != nil {
		return f.FetchHouseholdAvatarFunc(ctx, req)
	}
	return nil, "", frontend.ErrIdentityUnavailable
}

var _ frontend.HouseholdProfileAuth = PlexHomeIdentity{}

// Capabilities is a configurable fake for the host capability provider.
type Capabilities struct {
	BuildFunc            func(context.Context, frontend.CapabilityRequest) (frontend.CapabilityResult, error)
	ApplyClientRulesFunc func(frontend.HostQualityConfig, core.ClientCaps, *core.Viewer, string) core.ClientCaps
}

func (f Capabilities) Build(ctx context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
	if f.BuildFunc != nil {
		return f.BuildFunc(ctx, req)
	}
	return frontend.CapabilityResult{}, nil
}

func (f Capabilities) ApplyClientRules(q frontend.HostQualityConfig, c core.ClientCaps, v *core.Viewer, media string) core.ClientCaps {
	if f.ApplyClientRulesFunc != nil {
		return f.ApplyClientRulesFunc(q, c, v, media)
	}
	return c
}

var _ frontend.Capabilities = Capabilities{}

// VirtualPaths supplies configurable viewer-scoped virtual paths.
type VirtualPaths struct {
	PathFunc  func(context.Context, *core.Viewer, core.Device, core.RatingKey) (string, error)
	PathsFunc func(context.Context, *core.Viewer, core.Device, []core.RatingKey) (map[core.RatingKey]string, error)
	BaseFunc  func(context.Context, *http.Request) (string, error)
}

func (f VirtualPaths) Path(ctx context.Context, v *core.Viewer, d core.Device, key core.RatingKey) (string, error) {
	if f.PathFunc != nil {
		return f.PathFunc(ctx, v, d, key)
	}
	return "", core.ErrNotFound
}
func (f VirtualPaths) Paths(ctx context.Context, v *core.Viewer, d core.Device, keys []core.RatingKey) (map[core.RatingKey]string, error) {
	if f.PathsFunc != nil {
		return f.PathsFunc(ctx, v, d, keys)
	}
	return map[core.RatingKey]string{}, nil
}
func (f VirtualPaths) Base(ctx context.Context, r *http.Request) (string, error) {
	if f.BaseFunc != nil {
		return f.BaseFunc(ctx, r)
	}
	return "", core.ErrNotAvailable
}

// Preferences is a configurable fake for protocol presentation state.
type Preferences struct {
	GetFunc    func(context.Context, *core.Viewer, string, string) (json.RawMessage, error)
	PutFunc    func(context.Context, *core.Viewer, string, string, json.RawMessage) error
	DeleteFunc func(context.Context, *core.Viewer, string, string) error
	UpdateFunc func(context.Context, *core.Viewer, string, string, frontend.PreferenceUpdate) error
}

func (f Preferences) Get(ctx context.Context, v *core.Viewer, client, key string) (json.RawMessage, error) {
	if f.GetFunc != nil {
		return f.GetFunc(ctx, v, client, key)
	}
	return nil, frontend.ErrPreferencesNotFound
}
func (f Preferences) Put(ctx context.Context, v *core.Viewer, client, key string, data json.RawMessage) error {
	if f.PutFunc != nil {
		return f.PutFunc(ctx, v, client, key, data)
	}
	return nil
}

// Update defaults to a sequential read and write for simple fixtures.
// Concurrent fixtures can supply their own transactional implementation.
func (f Preferences) Update(ctx context.Context, v *core.Viewer, client, key string, update frontend.PreferenceUpdate) error {
	if f.UpdateFunc != nil {
		return f.UpdateFunc(ctx, v, client, key, update)
	}
	current, err := f.Get(ctx, v, client, key)
	if err != nil && err != frontend.ErrPreferencesNotFound {
		return err
	}
	next, err := update(current)
	if err != nil {
		return err
	}
	return f.Put(ctx, v, client, key, next)
}
func (f Preferences) Delete(ctx context.Context, v *core.Viewer, client, key string) error {
	if f.DeleteFunc != nil {
		return f.DeleteFunc(ctx, v, client, key)
	}
	return nil
}

var _ frontend.Preferences = Preferences{}

// LiveTV is a configurable fake for viewer-scoped live television.
type LiveTV struct {
	EnabledFunc          func() bool
	VisibleToFunc        func(context.Context, *frontend.User) bool
	ChannelsFunc         func(context.Context, *core.Viewer) ([]frontend.LiveChannel, error)
	GroupsFunc           func(context.Context, *core.Viewer) ([]frontend.LiveGroup, error)
	GroupChannelsFunc    func(context.Context, *core.Viewer, string) ([]frontend.LiveChannel, error)
	GuidePageFunc        func(context.Context, *core.Viewer, frontend.LiveGuidePageQuery) (frontend.LiveGuidePage, error)
	GuideFunc            func(context.Context, *core.Viewer, frontend.LiveGuideQuery) ([]frontend.LiveProgramme, error)
	ResolveChannelFunc   func(context.Context, *core.Viewer, string) (frontend.LiveChannel, error)
	ResolveProgrammeFunc func(context.Context, *core.Viewer, string, frontend.LiveGuideQuery) (frontend.LiveProgramme, error)
}

func (f LiveTV) Groups(ctx context.Context, v *core.Viewer) ([]frontend.LiveGroup, error) {
	if f.GroupsFunc != nil {
		return f.GroupsFunc(ctx, v)
	}
	return nil, nil
}
func (f LiveTV) GroupChannels(ctx context.Context, v *core.Viewer, id string) ([]frontend.LiveChannel, error) {
	if f.GroupChannelsFunc != nil {
		return f.GroupChannelsFunc(ctx, v, id)
	}
	return nil, core.ErrNotFound
}

func (f LiveTV) Enabled() bool {
	if f.EnabledFunc != nil {
		return f.EnabledFunc()
	}
	return true
}
func (f LiveTV) Channels(ctx context.Context, v *core.Viewer) ([]frontend.LiveChannel, error) {
	if f.ChannelsFunc != nil {
		return f.ChannelsFunc(ctx, v)
	}
	return nil, nil
}
func (f LiveTV) Guide(ctx context.Context, v *core.Viewer, q frontend.LiveGuideQuery) ([]frontend.LiveProgramme, error) {
	if f.GuideFunc != nil {
		return f.GuideFunc(ctx, v, q)
	}
	return nil, nil
}
func (f LiveTV) GuidePage(ctx context.Context, v *core.Viewer, q frontend.LiveGuidePageQuery) (frontend.LiveGuidePage, error) {
	if f.GuidePageFunc != nil {
		return f.GuidePageFunc(ctx, v, q)
	}
	if !q.Until.After(q.From) || q.Until.Sub(q.From) > frontend.MaxLiveGuideSpan {
		return frontend.LiveGuidePage{}, frontend.ErrLiveGuideQuery
	}
	query := q.LiveGuideQuery
	query.Limit = 0
	rows, err := f.Guide(ctx, v, query)
	if err != nil {
		return frontend.LiveGuidePage{}, err
	}
	matches := make([]frontend.LiveProgramme, 0, len(rows))
	for _, p := range rows {
		if q.Filter.MatchesDates(p.Start, p.End) && q.Filter.MatchesGenres(p.Genres) && q.Filter.MatchesCategories(p) {
			matches = append(matches, p)
		}
	}
	page := frontend.LiveGuidePage{Total: len(matches), Snapshot: "fixture"}
	if q.CountOnly {
		return page, nil
	}
	start, end := paging.Bounds(len(matches), q.Offset, q.Limit)
	page.Items = matches[start:end]
	page.More = end < len(matches)
	channels, err := f.Channels(ctx, v)
	if err == nil {
		page.Channels = make(map[string]frontend.LiveChannel, len(channels))
		for _, c := range channels {
			page.Channels[c.ID] = c
		}
	}
	return page, nil
}
func (f LiveTV) ResolveChannelGUID(ctx context.Context, v *core.Viewer, id string) (frontend.LiveChannel, error) {
	if f.ResolveChannelFunc != nil {
		return f.ResolveChannelFunc(ctx, v, id)
	}
	return frontend.LiveChannel{}, core.ErrNotFound
}
func (f LiveTV) ResolveProgrammeGUID(ctx context.Context, v *core.Viewer, id string, q frontend.LiveGuideQuery) (frontend.LiveProgramme, error) {
	if f.ResolveProgrammeFunc != nil {
		return f.ResolveProgrammeFunc(ctx, v, id, q)
	}
	return frontend.LiveProgramme{}, core.ErrNotFound
}
func (f LiveTV) VisibleTo(ctx context.Context, u *frontend.User) bool {
	if f.VisibleToFunc != nil {
		return f.VisibleToFunc(ctx, u)
	}
	return u != nil && f.Enabled()
}
func (f LiveTV) ServeXMLTV(w http.ResponseWriter, r *http.Request, _ *frontend.User) {
	http.NotFound(w, r)
}
func (f LiveTV) Stop(context.Context, string, *frontend.User) error { return core.ErrNotFound }
func (f LiveTV) ServeDASHPart(w http.ResponseWriter, r *http.Request, _ string, _ *frontend.User, _, _ int, _ bool) {
	http.NotFound(w, r)
}
func (f LiveTV) ServePlaylist(w http.ResponseWriter, r *http.Request, _ string, _ *frontend.User) {
	http.NotFound(w, r)
}
func (f LiveTV) ServeRelaySegment(w http.ResponseWriter, r *http.Request, _ string, _ int, _ *frontend.User) {
	http.NotFound(w, r)
}
func (f LiveTV) ServeResource(w http.ResponseWriter, r *http.Request, _, _ string, _ *frontend.User) {
	http.NotFound(w, r)
}
func (f LiveTV) AllowedChannels(context.Context, *frontend.User) ([]frontend.LiveTVChannel, error) {
	return nil, nil
}
func (f LiveTV) AllowedChannel(context.Context, *frontend.User, string) (frontend.LiveTVChannel, error) {
	return frontend.LiveTVChannel{}, core.ErrNotFound
}
func (f LiveTV) Channel(context.Context, string) (frontend.LiveTVChannel, error) {
	return frontend.LiveTVChannel{}, core.ErrNotFound
}
func (f LiveTV) ChannelForViewer(context.Context, *frontend.User, string) (frontend.LiveTVChannel, error) {
	return frontend.LiveTVChannel{}, core.ErrNotFound
}
func (f LiveTV) AllChannels(context.Context) ([]frontend.LiveTVChannel, error) { return nil, nil }
func (f LiveTV) ChannelPermitted(context.Context, *frontend.User, string) (bool, error) {
	return false, nil
}
func (f LiveTV) PermittedChannels(context.Context, *frontend.User, []string) (map[string]frontend.LiveTVChannel, error) {
	return nil, nil
}
func (f LiveTV) LineupChangedFor(*frontend.User) time.Time { return time.Time{} }
func (f LiveTV) GuideForChannels(context.Context, *frontend.User, time.Time, time.Time, []string) ([]frontend.LiveTVProgramme, error) {
	return nil, nil
}
func (f LiveTV) GuideWindow(context.Context, *frontend.User, time.Time, time.Time) ([]frontend.LiveTVProgramme, error) {
	return nil, nil
}
func (f LiveTV) GuideChannelLogos(context.Context, []frontend.LiveTVChannel) map[string]string {
	return map[string]string{}
}

func (f LiveTV) GuideChannelLogo(context.Context, frontend.LiveTVChannel) string { return "" }
func (f LiveTV) TuneWithSession(context.Context, *frontend.User, string, frontend.ClientCaps, string) (frontend.LiveTVSessionInfo, error) {
	return frontend.LiveTVSessionInfo{}, core.ErrNotFound
}
func (f LiveTV) Sessions(context.Context, *frontend.User) []frontend.LiveTVSessionInfo { return nil }
func (f LiveTV) Session(context.Context, string, *frontend.User) (frontend.LiveTVSessionInfo, error) {
	return frontend.LiveTVSessionInfo{}, core.ErrNotFound
}
func (f LiveTV) ServeDASH(http.ResponseWriter, *http.Request, string, *frontend.User) error {
	return core.ErrNotFound
}
func (f LiveTV) ServeHTTP(http.ResponseWriter, *http.Request, string, *frontend.User) error {
	return core.ErrNotFound
}
func (f LiveTV) ViewingSessions() []*frontend.PlaySession { return nil }
func (f LiveTV) NoteClientActivity()                      {}
func (f LiveTV) AuthenticateMediaGrant(*http.Request, func(context.Context, int64) *frontend.User) (*frontend.User, bool) {
	return nil, false
}
func (f LiveTV) LogoKey() []byte { return nil }

var _ frontend.LiveTV = LiveTV{}

// Artwork is a default fake for frontend.Artwork.
type Artwork struct{}

func (Artwork) List(context.Context, frontend.ArtworkRequest) ([]frontend.Image, bool, error) {
	return nil, false, nil
}
func (Artwork) Read(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
	return nil, "", core.ErrNotFound
}
func (Artwork) RemoteCache() frontend.ArtworkImageCache      { return nil }
func (Artwork) PaletteCache() frontend.ArtworkPaletteCache   { return nil }
func (Artwork) PosterRenderer() frontend.TitlePosterRenderer { return nil }
func (Artwork) ImageURLFunc() frontend.ImageURLFunc          { return nil }

var _ frontend.Artwork = Artwork{}

func (f Identity) IssueRefresh(ctx context.Context, token string, d core.Device) (string, error) {
	if f.IssueRefreshFunc != nil {
		return f.IssueRefreshFunc(ctx, token, d)
	}
	return "", frontend.ErrIdentityUnavailable
}
func (f Identity) Refresh(ctx context.Context, token string, d core.Device) (string, string, error) {
	if f.RefreshFunc != nil {
		return f.RefreshFunc(ctx, token, d)
	}
	return "", "", frontend.ErrIdentityUnavailable
}

func (f Experience) SetWatchlist(c context.Context, v *core.Viewer, k core.RatingKey, on bool) error {
	if f.SetWatchlistFunc != nil {
		return f.SetWatchlistFunc(c, v, k, on)
	}
	return nil
}

// TrackPreferences is a configurable fake for shared viewer track settings.
type TrackPreferences struct {
	GetFunc func(context.Context, *core.Viewer) (frontend.TrackPreferences, error)
	SetFunc func(context.Context, *core.Viewer, []string, string) error
}

func (f TrackPreferences) Get(ctx context.Context, v *core.Viewer) (frontend.TrackPreferences, error) {
	if f.GetFunc != nil {
		return f.GetFunc(ctx, v)
	}
	return frontend.TrackPreferences{}, frontend.ErrPreferencesNotFound
}
func (f TrackPreferences) SetSubtitle(ctx context.Context, v *core.Viewer, languages []string, mode string) error {
	if f.SetFunc != nil {
		return f.SetFunc(ctx, v, languages, mode)
	}
	return frontend.ErrPreferencesNotFound
}

func (Experience) LibraryGUIDs() frontend.LibraryGUIDs       { return nil }
func (Experience) LibraryMetadata() frontend.LibraryMetadata { return nil }
func (Experience) Markers(context.Context, core.RatingKey, core.MediaInfo) ([]frontend.MarkerRange, error) {
	return nil, nil
}

func (Sessions) TrickplayAvailable(string) bool                      { return false }
func (Sessions) TrickplayBIF(string) ([]byte, bool)                  { return nil, false }
func (Sessions) TrickplayFrame(string, time.Duration) ([]byte, bool) { return nil, false }
func (Sessions) CancelTrickplay(string)                              {}

func (TrackPreferences) Select(context.Context, int64, core.RatingKey, core.MediaInfo, string) (frontend.PlaybackPreferenceSelection, error) {
	return frontend.PlaybackPreferenceSelection{}, nil
}
func (TrackPreferences) Remember(context.Context, int64, core.RatingKey, string, *core.StreamInfo) error {
	return nil
}
func (TrackPreferences) GetRules(context.Context, int64) (frontend.PlaybackPreferenceRules, error) {
	return frontend.PlaybackPreferenceRules{}, nil
}
func (TrackPreferences) HasViewerRules(context.Context, int64) (bool, error) { return false, nil }
func (TrackPreferences) ForgetChoice(context.Context, int64, core.RatingKey, string) error {
	return nil
}
func (TrackPreferences) SubtitleOff(context.Context, int64, core.RatingKey) (bool, error) {
	return false, nil
}
func (TrackPreferences) PreloadChoices(context.Context, int64, []core.RatingKey) error { return nil }

func (f Sessions) ReportSample(ctx context.Context, a frontend.SessionAccess, id string, sample frontend.ProgressSample) (frontend.ReportOutcome, error) {
	if f.ReportSampleFunc != nil {
		return f.ReportSampleFunc(ctx, a, id, sample)
	}
	status := "playing"
	if sample.Paused {
		status = "paused"
	}
	if sample.Stop {
		status = "stopped"
	}
	err := f.Report(ctx, a, id, frontend.Timeline{PlaybackID: id, ClientSessionID: sample.InstallationID, Position: time.Duration(sample.PositionSeconds * float64(time.Second)), Sequence: sample.Sequence, State: status})
	if err == nil && sample.Stop {
		err = f.Stop(ctx, a, id)
	}
	return frontend.ReportApplied, err
}

// CachedPaths models a host with already resolved, authorized paths.
func (f VirtualPaths) CachedPaths(ctx context.Context, v *core.Viewer, d core.Device, keys []core.RatingKey) (map[core.RatingKey]string, error) {
	return f.Paths(ctx, v, d, keys)
}
