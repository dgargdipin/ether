package frontend

import (
	"cmp"
	"context"
	crand "crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	plexmeta "github.com/braedonsaunders/ether/internal/plexmeta"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/trackmatch"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// This file holds the session/experience host contracts protocol adapters
// (Plex included) use instead of importing internal/sessions or
// internal/experience. Implementations of the pure policy helpers live here;
// stateful services stay in their domain packages and are wired by the app.

// AccessPolicy adds owner-defined restrictions to the mandatory title guard.
type AccessPolicy interface {
	Allowed(*core.User, *core.Title) bool
}

// ScheduledTitleAllowed applies the direct catalogue and maturity rules for
// a scheduled item using the caller's batched policy evidence.
func ScheduledTitleAllowed(ctx context.Context, policy AccessPolicy, viewer *core.User, title *core.Title) bool {
	if prepared, ok := policy.(interface {
		ScheduledAllowedInContext(context.Context, *core.User, *core.Title) bool
	}); ok {
		return TitleAllowedContext(ctx, titleAccessFunc(func(viewer *core.User, title *core.Title) bool {
			return prepared.ScheduledAllowedInContext(ctx, viewer, title)
		}), viewer, title)
	}
	return TitleAllowedContext(ctx, policy, viewer, title)
}

type titleAccessFunc func(*core.User, *core.Title) bool

func (allow titleAccessFunc) Allowed(viewer *core.User, title *core.Title) bool {
	return allow(viewer, title)
}

// TitleAllowedContext applies the mandatory content guards and the owner's
// policy using ctx when the policy supports context-aware checks (such as
// request cancellation or an Arr library visibility scope).
func TitleAllowedContext(ctx context.Context, policy AccessPolicy, viewer *core.User, title *core.Title) bool {
	if title == nil || title.Adult {
		return false
	}
	if viewer != nil {
		enf := contentrating.EffectiveEnforcement(title.EnforcementRating, title.ContentRating, title.Adult, title.Keywords)
		if contentrating.EnforceExceeds(enf, viewer.MaxContentRating) {
			return false
		}
	}
	if policy == nil {
		return true
	}
	if scoped, ok := policy.(interface {
		AllowedInContext(context.Context, *core.User, *core.Title) bool
	}); ok {
		return scoped.AllowedInContext(ctx, viewer, title)
	}
	return policy.Allowed(viewer, title)
}

// PlaybackRatingBlocked checks the viewer's rating ceiling, including an inherited show rating.
func PlaybackRatingBlocked(ctx context.Context, viewer *core.User, title *core.Title, get func(context.Context, core.RatingKey) (*core.Title, error)) bool {
	if viewer == nil || viewer.MaxContentRating == "" || title == nil {
		return false
	}
	if !TitleAllowedContext(ctx, nil, viewer, title) && !title.Adult {
		return true
	}
	if title.ShowKey != 0 && get != nil {
		show, err := get(ctx, title.ShowKey)
		return err == nil && show != nil && !show.Adult && !TitleAllowedContext(ctx, nil, viewer, show)
	}
	return false
}

// SectionAllowed applies a viewer's library restrictions to an existing section.
// An empty restriction list means all sections, as it does for an owner.
func SectionAllowed(viewer *core.User, id int) bool {
	if viewer == nil || viewer.IsOwner || len(viewer.AllowedLibraries) == 0 {
		return true
	}
	for _, allowed := range viewer.AllowedLibraries {
		if allowed == core.LibraryID(id) {
			return true
		}
	}
	return false
}

// Visibility applies content, library and inherited show restrictions. The
// section lookup returns false for media types with no configured library.
type Visibility struct {
	Policy     AccessPolicy
	SectionFor func(core.MediaType) (int, bool)
	// TitleScope, when set, replaces the type-based section check and can
	// supply the library scope used when evaluating title policy.
	TitleScope func(context.Context, *core.User, *core.Title) (context.Context, bool)
	// PrepareTitleScope batches library admission for a window of candidates.
	PrepareTitleScope func(context.Context, *core.User, []core.Title) context.Context
	// PrepareTitleChecks batches surface-specific reads without changing
	// how TitleScope is applied to a child or its parent.
	PrepareTitleChecks func(context.Context, *core.User, []core.Title) context.Context
	// LocalMovies provides an alternate admission backed by current file membership.
	LocalMovies     func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	GetTitle        func(context.Context, core.RatingKey) (*core.Title, error)
	FilterAvailable func(context.Context, []core.Title) []core.Title
	// JudgedOnFacts returns, for one request, whether FilterAvailable judges
	// a title on its full facts rather than its row. Nil with FilterAvailable
	// set means every title may be.
	JudgedOnFacts func(context.Context) func(core.Title) bool
	Sessions      func() []*core.PlaySession
}

// TitleFacts is what the access policy reads of a title beyond its row for
// viewer (core.TitleFacts). A policy that does not say may read any of them.
func (v Visibility) TitleFacts(viewer *core.User) core.TitleFacts {
	if v.Policy == nil {
		return 0
	}
	if p, ok := v.Policy.(interface {
		TitleFacts(*core.User) core.TitleFacts
	}); ok {
		return p.TitleFacts(viewer)
	}
	return core.VisibilityFacts
}

// FactJudge is JudgedOnFacts for one request: nil when no title is,
// false when the visibility cannot tell.
func (v Visibility) FactJudge(ctx context.Context) (func(core.Title) bool, bool) {
	if v.FilterAvailable == nil {
		return nil, true
	}
	if v.JudgedOnFacts == nil {
		return nil, false
	}
	return v.JudgedOnFacts(ctx), true
}

func (v Visibility) TitleAllowedContext(ctx context.Context, viewer *core.User, title *core.Title) bool {
	scoped, ok := v.titleScope(ctx, viewer, title)
	if ok && TitleAllowedContext(scoped, v.Policy, viewer, title) {
		return true
	}
	return title != nil && v.LocalMovieAllowed(ctx, viewer, title.Key)
}

func (v Visibility) titleScope(ctx context.Context, viewer *core.User, title *core.Title) (context.Context, bool) {
	if title == nil {
		return ctx, false
	}
	if v.TitleScope != nil && (v.PrepareTitleScope == nil || LibraryRestricted(viewer)) {
		return v.TitleScope(ctx, viewer, title)
	}
	return ctx, v.sectionAllowsTitle(viewer, title)
}

func (v Visibility) sectionAllowsTitle(viewer *core.User, title *core.Title) bool {
	if title == nil {
		return false
	}
	if v.SectionFor == nil {
		return true
	}
	if title.Key.IsLocalPersonalKey() && title.LibraryID > 0 {
		return SectionAllowed(viewer, int(title.LibraryID))
	}
	id, ok := v.SectionFor(title.Type)
	if !ok {
		switch title.Type {
		case core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode:
			return false
		}
	}
	return !ok || SectionAllowed(viewer, id)
}

// Playable checks inherited show policy without requiring discovery evidence.
func (v Visibility) Playable(ctx context.Context, viewer *core.User, title *core.Title) bool {
	ok, _ := v.PlayableResult(ctx, viewer, title)
	return ok
}

// PlayableResult also reports an unavailable parent lookup.
func (v Visibility) PlayableResult(ctx context.Context, viewer *core.User, title *core.Title) (bool, error) {
	return v.titleVisible(ctx, viewer, title, false)
}

// Visible includes availability in addition to the playback policy.
func (v Visibility) Visible(ctx context.Context, viewer *core.User, title *core.Title) bool {
	ok, _ := v.VisibleResult(ctx, viewer, title)
	return ok
}

// VisibleResult also reports an unavailable parent lookup.
func (v Visibility) VisibleResult(ctx context.Context, viewer *core.User, title *core.Title) (bool, error) {
	return v.titleVisible(ctx, viewer, title, true)
}

func (v Visibility) titleVisible(ctx context.Context, viewer *core.User, title *core.Title, checkAvailability bool) (bool, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if title != nil && v.LocalMovieAllowed(ctx, viewer, title.Key) {
		return true, nil
	}
	ctx, ok := v.titleScope(ctx, viewer, title)
	if !ok || !TitleAllowedContext(ctx, v.Policy, viewer, title) {
		return false, nil
	}
	if checkAvailability && len(v.Available(ctx, viewer, []core.Title{*title})) == 0 {
		return false, nil
	}
	return v.parentAllowed(ctx, viewer, title)
}

func (v Visibility) parentAllowed(ctx context.Context, viewer *core.User, title *core.Title) (bool, error) {
	if title.ShowKey == 0 {
		return true, nil
	}
	if v.GetTitle == nil {
		return false, nil
	}
	show, err := v.GetTitle(ctx, title.ShowKey)
	if errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if v.PrepareTitleScope != nil && LibraryRestricted(viewer) {
		// The child already proved library membership. Apply inherited safety
		// in that scope, including for libraries that index children directly.
		return TitleAllowedContext(ctx, v.Policy, viewer, show), nil
	}
	return v.TitleAllowedContext(ctx, viewer, show), nil
}

// RowTitle checks policy for entries already selected from a trusted row.
// A viewer's saved titles remain visible before a playable source exists.
func (v Visibility) RowTitle(ctx context.Context, viewer *core.User, title *core.Title, watchlist bool) bool {
	if watchlist {
		return v.Playable(ctx, viewer, title)
	}
	return v.Visible(ctx, viewer, title)
}

// IndexedSeasonPolicy reports whether SQL can represent season visibility
// with its uniform specials filter, or must allow for library exceptions.
func (v Visibility) IndexedSeasonPolicy(ctx context.Context) (hideSpecials, exceptions bool) {
	if policy, ok := v.Policy.(interface {
		IndexedSeasonPolicy(context.Context) (bool, bool)
	}); ok {
		return policy.IndexedSeasonPolicy(ctx)
	}
	return false, false
}

// IndexedSeasonFilter returns the policy for stored child pages. Fallback
// means visibility must be evaluated on projected children before paging.
func (v Visibility) IndexedSeasonFilter(ctx context.Context) (*core.IndexedSeasonFilter, bool, error) {
	if policy, ok := v.Policy.(interface {
		IndexedSeasonFilter(context.Context) (*core.IndexedSeasonFilter, bool, error)
	}); ok {
		return policy.IndexedSeasonFilter(ctx)
	}
	hide, fallback := v.IndexedSeasonPolicy(ctx)
	if hide && !fallback {
		return &core.IndexedSeasonFilter{}, false, nil
	}
	return nil, fallback, nil
}

// Listed applies presentation rules to a batch independently of availability
// and playback. The same policy is used on native Plex and shared surfaces.
func (v Visibility) Listed(ctx context.Context, titles []core.Title) []core.Title {
	if policy, ok := v.Policy.(interface {
		FilterListed(context.Context, []core.Title) []core.Title
	}); ok {
		return policy.FilterListed(ctx, titles)
	}
	return titles
}

// Available filters discovery evidence, retaining a viewer's open sources.
// Callers must separately enforce title policy.
func (v Visibility) Available(ctx context.Context, viewer *core.User, titles []core.Title) []core.Title {
	if v.LocalMovies == nil {
		return v.available(ctx, viewer, titles)
	}
	available := v.available(ctx, viewer, slices.Clone(titles))
	if len(available) == len(titles) {
		return available
	}
	kept := make(map[core.RatingKey]bool, len(available))
	for _, title := range available {
		kept[title.Key] = true
	}
	var missing []core.RatingKey
	for _, title := range titles {
		if !kept[title.Key] && title.Key.Kind() == core.KindMovie {
			missing = append(missing, title.Key)
		}
	}
	local, _ := ReadLocalMovieAdmission(ctx, viewer, missing, v.LocalMovies)
	if len(local) == 0 {
		return available
	}
	out := make([]core.Title, 0, len(titles))
	for _, title := range titles {
		if _, admitted := local[title.Key]; admitted || kept[title.Key] {
			out = append(out, title)
		}
	}
	return out
}

func (v Visibility) available(ctx context.Context, viewer *core.User, titles []core.Title) []core.Title {
	ctx = core.WithCatalogViewer(ctx, viewer)
	titles = v.Listed(ctx, titles)
	if !core.DiscoveryRulesWaived(ctx) {
		// The policy reads its stored evidence for the batch once, so the
		// check of each title below reads none.
		if preparer, ok := v.Policy.(VisibilityEvidencePreparer); ok && len(titles) != 0 {
			ctx = preparer.PrepareVisibilityEvidence(ctx, viewer, titles)
		}
		var allowed func(*core.User, *core.Title) bool
		if policy, ok := v.Policy.(interface {
			DiscoveryAllowed(*core.User, *core.Title) bool
		}); ok {
			allowed = policy.DiscoveryAllowed
		}
		if policy, ok := v.Policy.(interface {
			DiscoveryAllowedContext(context.Context, *core.User, *core.Title) bool
		}); ok {
			allowed = func(viewer *core.User, title *core.Title) bool {
				return policy.DiscoveryAllowedContext(ctx, viewer, title)
			}
		}
		if scope, scoped := core.LibraryVisibilityScope(ctx); scoped {
			if policy, ok := v.Policy.(interface {
				DiscoveryAllowedInLibraryContext(context.Context, core.Filter, *core.User, *core.Title) bool
			}); ok {
				allowed = func(viewer *core.User, title *core.Title) bool {
					return policy.DiscoveryAllowedInLibraryContext(ctx, scope, viewer, title)
				}
			} else if policy, ok := v.Policy.(interface {
				DiscoveryAllowedInLibrary(core.Filter, *core.User, *core.Title) bool
			}); ok {
				allowed = func(viewer *core.User, title *core.Title) bool {
					return policy.DiscoveryAllowedInLibrary(scope, viewer, title)
				}
			}
		}
		if allowed != nil {
			out := make([]core.Title, 0, len(titles))
			for _, title := range titles {
				if allowed(viewer, &title) {
					out = append(out, title)
				}
			}
			titles = out
		}
	}
	if v.FilterAvailable == nil {
		return titles
	}
	filtered := v.FilterAvailable(ctx, titles)
	if len(filtered) == len(titles) || viewer == nil || v.Sessions == nil {
		return filtered
	}
	keep := map[core.RatingKey]bool{}
	for _, title := range filtered {
		keep[title.Key] = true
	}
	for _, session := range v.Sessions() {
		if session != nil && session.UserID == viewer.ID {
			keep[session.Key] = true
		}
	}
	out := make([]core.Title, 0, len(titles))
	for _, title := range titles {
		if keep[title.Key] {
			out = append(out, title)
		}
	}
	return out
}

// CollectionAllowed checks the library restriction for a collection.
func (v Visibility) CollectionAllowed(viewer *core.User, c *core.Collection) bool {
	// Network cards prove membership across the viewer's visible libraries
	// before they reach this check. TypeShow is their presentation type.
	if c.Key.IsHomeNetwork() {
		return true
	}
	if c.Type != core.TypeMovie && c.Type != core.TypeShow {
		return true
	}
	if v.SectionFor == nil {
		return true
	}
	id, ok := v.SectionFor(c.Type)
	return !ok || SectionAllowed(viewer, id)
}

// UpcomingItems retains the existing placeholder discovery rules for a page.
func (v Visibility) UpcomingItems(ctx context.Context, viewer *core.User, items []core.Title, now func() time.Time) []core.Title {
	ctx = core.WithCatalogViewer(ctx, viewer)
	items = v.Listed(ctx, items)
	ctx = v.PrepareLocalMovies(ctx, viewer, items)
	nowVal := time.Now()
	if now != nil {
		nowVal = now()
	}
	allowed := make([]bool, len(items))
	future := make([]bool, len(items))
	var released []core.Title
	for i := range items {
		title := &items[i]
		if !v.Playable(ctx, viewer, title) || title.Released.IsZero() {
			continue
		}
		allowed[i] = true
		if title.IsFutureRelease(nowVal) {
			future[i] = true
		} else {
			released = append(released, *title)
		}
	}
	availSet := make(map[core.RatingKey]bool, len(released))
	if len(released) > 0 {
		for _, t := range v.Available(ctx, viewer, released) {
			availSet[t.Key] = true
		}
	}
	seen := make(map[core.RatingKey]bool, len(items))
	out := make([]core.Title, 0, len(items))
	for i, title := range items {
		if !allowed[i] || seen[title.Key] {
			continue
		}
		if !future[i] && !availSet[title.Key] {
			continue
		}
		seen[title.Key] = true
		out = append(out, title)
	}
	return out
}

// TitlesAllowedContext filters the title/section guard using ctx.
func (v Visibility) TitlesAllowedContext(ctx context.Context, viewer *core.User, titles []core.Title) []core.Title {
	_, allowed := v.AdmitTitles(ctx, viewer, titles)
	return allowed
}

// AdmitTitles also returns the prepared context for subsequent inherited
// and availability checks on the same title batch.
func (v Visibility) AdmitTitles(ctx context.Context, viewer *core.User, titles []core.Title) (context.Context, []core.Title) {
	ctx = v.PrepareTitles(ctx, viewer, titles)
	out := make([]core.Title, 0, len(titles))
	for i := range titles {
		if v.TitleAllowedContext(ctx, viewer, &titles[i]) {
			out = append(out, titles[i])
		}
	}
	return ctx, out
}

// TitlesAllowedByRow prepares policy evidence once for rows that share
// the same policy, preserving each row's order and duplicate titles.
func (v Visibility) TitlesAllowedByRow(ctx context.Context, viewer *core.User, rows [][]core.Title) {
	var candidates []core.Title
	for _, row := range rows {
		candidates = append(candidates, row...)
	}
	if len(candidates) == 0 {
		return
	}
	ctx = v.PrepareTitles(ctx, viewer, candidates)
	for i, titles := range rows {
		allowed := make([]core.Title, 0, len(titles))
		for _, title := range titles {
			if v.TitleAllowedContext(ctx, viewer, &title) {
				allowed = append(allowed, title)
			}
		}
		rows[i] = allowed
	}
}

// MaySetViewerRating is the owner-console rule for changing a household rating cap.
// Delegated sessions and non-owners cannot write it.
func MaySetViewerRating(actor *core.Viewer, active *core.User) bool {
	return actor != nil && !actor.Delegated && active != nil && active.IsOwner
}

// LibraryRestricted reports whether library grants limit this viewer.
func LibraryRestricted(u *core.User) bool {
	return u != nil && !u.IsOwner && len(u.AllowedLibraries) > 0
}

// ViewerRestricted chooses inherited visibility for limited or unknown policies.
func ViewerRestricted(policy AccessPolicy, u *core.User) bool {
	if u == nil {
		return true
	}
	if u.IsOwner {
		return false
	}
	if u.MaxContentRating != "" || len(u.AllowedLibraries) > 0 {
		return true
	}
	if policy == nil {
		return false
	}
	if p, ok := policy.(core.ArtworkAccessPolicy); ok {
		return p.Restricted(u)
	}
	return true
}

type SectionHubRevision struct {
	Generation, Visibility, Admissions, Revocations int64
}

// HomeRevision stamps a viewer's cached Home. Viewer changes the Home must
// show on the very next request: the latest watch-state write (Continue
// Watching, watched badges, ratings), playlists, watchlist, favorites and
// "not interested" exclusions. Policy is the shared viewer-policy epoch:
// it also moves on catalogue and guide changes, so only restricted viewers
// treat it as a hard input. Listing also tracks row membership, but omits
// playhead-only watch writes. An empty Listing means the source does not
// distinguish those writes. Ranking tracks the selected recommendation model
// and ranking window for caches that keep them separate from Viewer.
type HomeRevision struct {
	SectionMembership, SectionMembershipLoss int64
	SectionCollectionHash                    string
	SectionViewer, SectionGatePolicy         string
	SectionGateFallback                      uint64
	MovieHubs, ShowHubs                      SectionHubRevision
	ScopedSectionHubs, SectionUsesRules      bool
	SharedSectionGate                        bool
	Viewer                                   string
	// ViewerVisibility tracks viewer rules independently of watch state and
	// personalization. Empty means the source only provides the Viewer stamp.
	ViewerVisibility string
	// ViewerHidden tracks what the viewer hid or is not interested in.
	ViewerHidden string
	// AvailabilityRows tracks the evidence used by Newly Available Home rows.
	AvailabilityRows string
	Listing          string
	Ranking          string
	Recommendations  uint64
	Policy           int64
}

// MembershipStamp is the revision for reusable Home rows and pages.
func (r HomeRevision) MembershipStamp() string {
	if r.Listing != "" {
		return r.Listing
	}
	return r.Viewer
}

// ApplyMetadataDisplay applies a cached Plex metadata overlay's display
// fields to title.
func ApplyMetadataDisplay(title *core.Title, overlay MetadataOverlay) {
	plexmeta.ApplyDisplay(title, overlay)
}

// SaferMetadataRating is the stricter of a catalogue and overlay rating.
func SaferMetadataRating(catalogue, overlay string) string {
	return plexmeta.SaferRating(catalogue, overlay)
}

// MetadataOverlayRatingAllowed reports whether a cached metadata overlay's
// rating stays within viewer's content-rating cap when combined with the
// catalogue rating.
func MetadataOverlayRatingAllowed(viewer *core.User, catalogue, overlay string) bool {
	if viewer == nil || viewer.MaxContentRating == "" || overlay == "" {
		return true
	}
	return !contentrating.EnforceExceeds(SaferMetadataRating(catalogue, overlay), viewer.MaxContentRating)
}

// MetadataOverlayTitleAllowed combines title's mapped enforcement rating with
// a cached metadata overlay's rating under viewer's content-rating cap.
func MetadataOverlayTitleAllowed(viewer *core.User, title *core.Title, overlay string) bool {
	if title == nil {
		return false
	}
	enf := contentrating.EffectiveEnforcement(title.EnforcementRating, title.ContentRating, title.Adult, title.Keywords)
	return MetadataOverlayRatingAllowed(viewer, enf, overlay)
}

// DownloadsAllowed is shared capability admission; handlers still enforce it.
func DownloadsAllowed(viewer *core.User, ready, allowFriends bool, policy AccessPolicy) bool {
	if viewer == nil || !ready {
		return false
	}
	if viewer.IsOwner {
		return true
	}
	if p, ok := policy.(core.DownloadAccessPolicy); ok {
		return p.AllowDownloads(viewer)
	}
	return allowFriends
}

// WireID is the positive int32-range id Plex clients already parse.
// Offer rows use it directly and are not stream bindings.
func WireID(key core.RatingKey, slot string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strconv.FormatInt(int64(key), 10) + "/" + slot))
	return int64(h.Sum64()%2_000_000_000) + 1
}

// WithLocalPlayback marks playback authenticated solely by the local listener.
func WithLocalPlayback(ctx context.Context) context.Context {
	return context.WithValue(ctx, localPlaybackKey{}, true)
}

type localPlaybackKey struct{}

// LocalPlayback reports whether media reads must authenticate on the local listener.
func LocalPlayback(ctx context.Context) bool {
	local, _ := ctx.Value(localPlaybackKey{}).(bool)
	return local
}

type Binding[R any] struct {
	LocalOnly   bool   // this binding cannot issue portable media credentials
	ID          string // client "session" param
	StreamToken string // independent random capability; never a client-chosen ID
	PlayID      string // core.PlaySession.ID
	PlaybackID  string // explicit X-Plex-Session-IDentifier owning this encoder
	UserID      int64
	ClientID    string
	Key         core.RatingKey
	Requested   R // original Decision/start inputs, before policy refinement
	Decision    core.Decision
	Info        core.MediaInfo
	Subtitle    int // selected Subtitle's position in Info, -1 = none
	Caps        core.ClientCaps
	Opts        core.DecideOptions
	Offset      time.Duration
	Started     bool // StartHLS ran
	UpdatedAt   time.Time
	// A failed Decision for this binding (FailKey, FailErr at FailedAt):
	// the start request that follows it answers with the same error at
	// once instead of resolving again. One-shot and short-lived.
	FailKey  core.RatingKey
	FailErr  error
	FailedAt time.Time
	// ManifestIP/ManifestAt: the client address and time an authenticated
	// request last received this binding's stream manifest.
	ManifestIP netip.Addr
	ManifestAt time.Time
}

type QueueItem struct {
	ID    int64
	Key   core.RatingKey
	Added bool // explicit Up Next addition, distinct from original queue members
}

type PlayQueue struct {
	ID               int64
	UserID           int64
	ClientID         string
	Items            []QueueItem
	Original         []QueueItem // order before shuffle
	Selected         int         // index into items
	BaseOffset       int         // items preceding Items[0] when windowed to PlaylistExpandLimit
	TailCount        int         // items following Items[len-1] when windowed to PlaylistExpandLimit
	Shuffled         bool
	ShuffleSeed      uint64 // seed for a stored playlist shuffle
	SourceURI        string
	PlaylistID       core.RatingKey
	PlaylistTitle    string
	Version          int
	LastAdded        int64
	UpdatedAt        time.Time
	SuppressItem     int64
	SuppressRows     bool // mutation response only
	SuppressMetadata bool
	ForceOffsetZero  bool
	LiveSession      string // live queues resolve through LiveTV, never the catalogue

	Rev      int64     // clustered: stored row revision
	LoadedAt time.Time // clustered: when the cached copy was read or written
}

type storedItem struct {
	ID    int64          `json:"i"`
	Key   core.RatingKey `json:"k"`
	Added bool           `json:"a,omitempty"`
}

type storedQueue struct {
	ClientID      string         `json:"clientID,omitempty"`
	Items         []storedItem   `json:"items"`
	Original      []storedItem   `json:"original,omitempty"`
	Selected      int            `json:"selected"`
	BaseOffset    int            `json:"baseOffset,omitempty"`
	TailCount     int            `json:"tailCount,omitempty"`
	Shuffled      bool           `json:"shuffled,omitempty"`
	ShuffleSeed   uint64         `json:"shuffleSeed,omitempty"`
	SourceURI     string         `json:"sourceURI,omitempty"`
	PlaylistID    core.RatingKey `json:"playlistID,omitempty"`
	PlaylistTitle string         `json:"playlistTitle,omitempty"`
	Version       int            `json:"version"`
	LastAdded     int64          `json:"lastAdded,omitempty"`
	LiveSession   string         `json:"liveSession,omitempty"`
}

func toStored(items []QueueItem) []storedItem {
	out := make([]storedItem, len(items))
	for i, it := range items {
		out[i] = storedItem(it)
	}
	return out
}

func fromStored(items []storedItem) []QueueItem {
	if len(items) == 0 {
		return nil
	}
	out := make([]QueueItem, len(items))
	for i, it := range items {
		out[i] = QueueItem(it)
	}
	return out
}

func EncodeQueue(q *PlayQueue) (string, error) {
	b, err := json.Marshal(storedQueue{ClientID: q.ClientID, Items: toStored(q.Items), Original: toStored(q.Original),
		Selected: q.Selected, BaseOffset: q.BaseOffset, TailCount: q.TailCount, Shuffled: q.Shuffled, ShuffleSeed: q.ShuffleSeed, SourceURI: q.SourceURI, PlaylistID: q.PlaylistID,
		PlaylistTitle: q.PlaylistTitle, Version: q.Version, LastAdded: q.LastAdded, LiveSession: q.LiveSession})
	return string(b), err
}

func DecodeQueue(id, userID, rev, updated int64, data string) (*PlayQueue, error) {
	var sq storedQueue
	if err := json.Unmarshal([]byte(data), &sq); err != nil {
		return nil, err
	}
	q := &PlayQueue{ID: id, UserID: userID, ClientID: sq.ClientID, Items: fromStored(sq.Items),
		Original: fromStored(sq.Original), Selected: sq.Selected, BaseOffset: sq.BaseOffset, TailCount: sq.TailCount, Shuffled: sq.Shuffled, ShuffleSeed: sq.ShuffleSeed, SourceURI: sq.SourceURI,
		PlaylistID: sq.PlaylistID, PlaylistTitle: sq.PlaylistTitle, Version: sq.Version, LastAdded: sq.LastAdded, LiveSession: sq.LiveSession,
		UpdatedAt: time.UnixMilli(updated), Rev: rev}
	q.repairAddedAnchor()
	return q, nil
}

// InsertQueueItems uses occurrence IDs so repeated keys can appear in
// independent positions in both the active queue and the unshuffled order.
func (p *PlayQueue) InsertQueueItems(items []QueueItem, next bool) {
	if len(items) == 0 {
		return
	}
	items = slices.Clone(items)
	for i := range items {
		items[i].Added = true
	}
	selected := p.selectedItemID()
	p.Items = insertQueueItems(p.Items, selected, items, next)
	if p.Shuffled {
		p.Original = insertQueueItems(p.Original, selected, items, next)
	}
	if !next {
		p.LastAdded = items[len(items)-1].ID
	}
	p.Version++
}

func (p *PlayQueue) selectedItemID() int64 {
	if p.Selected >= 0 && p.Selected < len(p.Items) {
		return p.Items[p.Selected].ID
	}
	return 0
}

func insertQueueItems(order []QueueItem, selected int64, items []QueueItem, next bool) []QueueItem {
	at := QueueItemIndex(order, selected) + 1
	if !next {
		for at < len(order) && order[at].Added {
			at++
		}
	}
	return slices.Insert(order, at, items...)
}

func queuedAfterSelection(p *PlayQueue) []QueueItem {
	start := min(len(p.Items), max(0, p.Selected+1))
	end := start
	for end < len(p.Items) && p.Items[end].Added {
		end++
	}
	return p.Items[start:end]
}

// ShufflePlaylistWindow handles playlist sources that already provide all
// their members in memory.
func ShufflePlaylistWindow(pl *Playlist, start RatingKey, seed uint64, limit int) (*Playlist, []int, int, error) {
	return core.ShufflePlaylistWindow(pl, start, seed, limit)
}

// StartPlaylistShuffle records the original order of the materialized
// occurrences. The visible items are already in seeded playlist order.
func (p *PlayQueue) StartPlaylistShuffle(seed uint64, ordinals []int) {
	indices := make([]int, len(ordinals))
	for i := range indices {
		indices[i] = i
	}
	slices.SortFunc(indices, func(a, b int) int { return cmp.Compare(ordinals[a], ordinals[b]) })
	p.Original = make([]QueueItem, len(indices))
	for i, index := range indices {
		p.Original[i] = p.Items[index]
	}
	p.Selected = 0
	p.ShuffleSeed = seed
	p.Shuffled = true
	p.Version++
}

func ShuffleQueue(p *PlayQueue) {
	if p.Shuffled || len(p.Items) < 2 || p.Selected < 0 || p.Selected >= len(p.Items) {
		return
	}
	p.Original = append([]QueueItem(nil), p.Items...)
	sel := p.Items[p.Selected]
	queued := queuedAfterSelection(p)
	rest := append(slices.Clone(p.Items[:p.Selected]), p.Items[p.Selected+1+len(queued):]...)
	rand.Shuffle(len(rest), func(i, j int) { rest[i], rest[j] = rest[j], rest[i] })
	p.Items = append(append([]QueueItem{sel}, queued...), rest...)
	p.Selected = 0
	p.Shuffled = true
	p.ShuffleSeed = 0
	p.Version++
}

func UnshuffleQueue(p *PlayQueue) {
	if !p.Shuffled {
		return
	}
	sel := p.selectedItemID()
	queued := queuedAfterSelection(p)
	present := make(map[int64]QueueItem, len(p.Items))
	for _, it := range p.Items {
		present[it.ID] = it
	}
	for _, it := range queued {
		delete(present, it.ID)
	}
	var original, missing []QueueItem
	for _, it := range p.Original {
		if current, ok := present[it.ID]; ok {
			original = append(original, current)
			delete(present, it.ID)
		}
	}
	// Older cleared queues may be missing the playing item from Original.
	for _, it := range p.Items {
		if _, ok := present[it.ID]; ok {
			missing = append(missing, it)
		}
	}
	restored := append(missing, original...)
	p.Items = insertQueueItems(restored, sel, queued, true)
	p.Original, p.Shuffled, p.ShuffleSeed = nil, false, 0
	p.Selected = QueueItemIndex(p.Items, sel)
	p.Version++
}

func QueueItemIndex(items []QueueItem, id int64) int {
	for i, it := range items {
		if it.ID == id {
			return i
		}
	}
	return -1
}

// PlayQueuePersistence connects shared queue transactions to node invalidation
// and outage reporting. Configure it before serving requests.
type PlayQueuePersistence struct {
	DB           *sql.DB
	Counter      func(context.Context, string, int) (int64, error)
	Invalidate   func(int64)
	Warn         func(string, error)
	ExpireResult func(error)
}

type DownloadItem struct {
	ID      int64
	QueueID int64
	Key     core.RatingKey
	Title   string // display Title, for the served filename

	Caps core.ClientCaps // as requested at add time (Download set at Run)
	User *core.User

	Status   string
	Error    string
	Progress float64 // 0..1
	Started  bool
	Cancel   context.CancelFunc
	// Run numbers each start of the Item, so a restarted job gets its own
	// playback session instead of sharing (and later stopping) the
	// previous Run's.
	Run int64

	Path       string
	Size       int64
	ReadyAt    time.Time
	VideoCodec string
	AudioCodec string
	Duration   time.Duration
	Bandwidth  int // requested maxVideoBitrate, kbps
	Burn       bool
	Booking    core.DownloadBooking
}

type DownloadQueue struct {
	// Admission serializes queue edits while quota is checked outside the store lock.
	Admission sync.Mutex
	ID        int64
	UserID    int64
	ClientID  string
	Items     []*DownloadItem
}

type DownloadStart struct {
	Item    *DownloadItem
	Context context.Context
	Run     int64
}

type DownloadRequest struct {
	Viewer    *core.User
	Item      core.RatingKey
	Caps      core.ClientCaps
	Run       int64
	NoRelease func(error) bool
	Prepared  func(*core.PlaySession) (core.DecideOptions, error)
	Progress  func(float64)
}

type DownloadPreparationError struct{ Err error }

type VariantRef struct {
	Key       core.RatingKey
	ReleaseID string
}

// StartHintKey names one remembered fallback. A title Key is the Dolby
// Vision HDR10-base hint for that title; a zero Key is client-wide: this
// viewer's client stalled on surround audio in segmented output.
type StartHintKey struct {
	UserID   int64
	ClientID string
	Key      core.RatingKey
}

// StreamBinding is one Plex-visible stream id. WireID is zero on bind;
// BindStream assigns it. SessionID is empty for library metadata and is
// the broker session id after Open. Estimated is true when the id was issued
// from pre-probe placeholder or estimated metadata rather than probed tracks.
type StreamBinding struct {
	WireID    int64
	SessionID string
	Key       core.RatingKey
	Index     int
	Info      core.StreamInfo
	Estimated bool
	// PartID scopes stream IDs for explicit version Parts. Auto uses zero.
	PartID int64
	// DistinguishSubtitleIndex is set for subtitles with identical descriptors in a Part.
	DistinguishSubtitleIndex bool
}

// SubtitleDescriptorSlot identifies a subtitle by its descriptor, independent
// of its position and source stream index.
func SubtitleDescriptorSlot(info core.StreamInfo) string {
	if info.External && info.ExternalURL != "" {
		return "external/" + info.ExternalURL
	}
	source := "embedded"
	if info.External {
		source = "external"
	}
	raw, _ := json.Marshal([]any{info.Language, info.Codec, source, info.Forced, info.Title})
	return "subtitle/" + string(raw)
}

// PlanAdmission is the source and the version and track selections for one
// Plex plan. Plan makes the direct, remux, or transcode decision from them.
// Open publishes that decision. The adapter renders it and does not decide again.
type PlanAdmission struct {
	Source               *core.PlaySession
	Media                core.MediaInfo
	Caps                 core.ClientCaps
	Options              core.DecideOptions
	PreferRemux          bool
	Protocol             string
	RemoteMaxBitrateKbps int
}

// DecisionOwner identifies the authenticated public player, independently of
// its encoder delivery handle.
type DecisionOwner struct {
	ID                  string
	UserID              int64
	ClientID, SessionID string
	// Generation identifies a delivery attempt within the public player.
	// It scopes stale timeline stops; it never authorizes another player.
	Generation string
	// Probe marks an arm made by a HEAD: it is kept in memory and never
	// written by the request (a cluster's Refresh shares it with peers).
	Probe bool
}

// VersionFlowKey scopes issued versions to one viewer, client and title.
type VersionFlowKey struct {
	UserID   int64
	ClientID string
	Key      core.RatingKey
}

type VersionSnapshot struct {
	Variants []core.ReleaseVariant
	Frozen   bool
	Until    time.Time
}

// PlaybackActivity is one Plex client's playback as the session list shows it.
// The broker is the only store. Cluster rows for these activities use
// protocol plex.
type PlaybackActivity struct {
	ID                                                     string
	DecisionSeen                                           bool
	PlayingSeen                                            bool
	SessionKey                                             int
	User                                                   core.User
	ClientID, Product, Version, Platform, PlatformVersion  string
	Device, DeviceName, Model, Vendor, SessionID, RemoteIP string
	ProfileName                                            string
	Remote                                                 bool
	Secure                                                 bool
	Key                                                    core.RatingKey
	State                                                  string
	Offset, Duration                                       time.Duration
	PlayQueueItemID                                        int64
	TranscodeID                                            string
	StartedAt, UpdatedAt, LastActionAt                     time.Time
}

// StartObservation is the evidence used by stalled-start detection.
type StartObservation interface {
	core.PlaybackPosition
	Decision() core.Decision
	Info() core.MediaInfo
}

type PartSource struct {
	Session               *core.PlaySession
	Matches               bool
	PreviousID            string
	AnonymousContinuation bool
}

func (q *PlayQueue) Snapshot() PlayQueue {
	cp := *q
	cp.Items = append([]QueueItem(nil), q.Items...)
	cp.Original = append([]QueueItem(nil), q.Original...)
	return cp
}

// ReanchorAdded refreshes the explicit append anchor after reordering.
func (q *PlayQueue) ReanchorAdded() {
	if q.LastAdded == 0 {
		return
	}
	for i := max(0, q.Selected+1); i < len(q.Items) && q.Items[i].Added; i++ {
		q.LastAdded = q.Items[i].ID
	}
	q.repairAddedAnchor()
}

func (q *PlayQueue) repairAddedAnchor() {
	if q.LastAdded != 0 && QueueItemIndex(q.Items, q.LastAdded) < 0 {
		q.LastAdded = 0
	}
}

func (q *DownloadQueue) Item(ID int64) *DownloadItem {
	for _, it := range q.Items {
		if it.ID == ID {
			return it
		}
	}
	return nil
}

func (e *DownloadPreparationError) Error() string { return e.Err.Error() }
func (e *DownloadPreparationError) Unwrap() error { return e.Err }

// Selections and BindingTable are generic; their small generic implementations
// live here and sessions aliases them.

// Selections stores per-viewer track choices. The adapter owns the value
// shape and translates wire stream identifiers before updating a choice.
type Selections[T any] struct {
	mu     sync.Mutex
	values map[[2]int64]T
}

func NewSelections[T any]() *Selections[T] { return &Selections[T]{values: map[[2]int64]T{}} }
func (s *Selections[T]) Get(viewer, item int64) T {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[[2]int64{viewer, item}]
}
func (s *Selections[T]) Update(viewer, item int64, fn func(*T)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.values) > 100_000 {
		s.values = map[[2]int64]T{}
	}
	key := [2]int64{viewer, item}
	value := s.values[key]
	fn(&value)
	s.values[key] = value
}

// decisionFailureTTL bounds how long a failed Decision answers the start
// request that follows it; after that a start resolves afresh.
const decisionFailureTTL = 15 * time.Second

type BindingTable[R any] struct {
	mu sync.Mutex
	m  map[string]*Binding[R]
}

func NewBindingTable[R any]() *BindingTable[R] { return &BindingTable[R]{m: map[string]*Binding[R]{}} }

func (t *BindingTable[R]) Put(e *Binding[R]) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if old, ok := t.m[e.ID]; ok {
		if old.UserID != e.UserID || old.ClientID != e.ClientID {
			return
		}
		// A client may reuse a public ID for another item. Capabilities from
		// the earlier playlist must not authorize the new item's stream.
		if old.Key == 0 || e.Key == 0 || old.Key == e.Key {
			e.StreamToken = old.StreamToken
		} else {
			e.StreamToken = ""
		}
		e.LocalOnly = e.LocalOnly || old.LocalOnly
	}
	if e.LocalOnly {
		e.StreamToken = ""
	} else if e.StreamToken == "" {
		e.StreamToken = crand.Text()
	}
	cp := *e
	t.m[e.ID] = &cp
}

// Claim reserves a client-chosen ID before any playback/transcoder work. A
// different viewer or device cannot replace, reuse, stop, or probe that binding.
func (t *BindingTable[R]) Claim(ID string, UserID int64, ClientID string, now time.Time) bool {
	return t.ClaimPlayback(ID, UserID, ClientID, now) == nil
}

// ClaimPlayback checks ownership under the same lock as the reservation.
func (t *BindingTable[R]) ClaimPlayback(ID string, UserID int64, ClientID string, now time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.m[ID]; ok {
		return e.checkOwner(UserID, ClientID)
	}
	t.m[ID] = &Binding[R]{ID: ID, UserID: UserID, ClientID: ClientID, StreamToken: crand.Text(), UpdatedAt: now}
	return nil
}

// CheckPlaybackOwner checks an existing binding without reserving a new ID.
func (t *BindingTable[R]) CheckPlaybackOwner(id string, userID int64, clientID string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if binding, ok := t.m[id]; ok {
		return binding.checkOwner(userID, clientID)
	}
	return nil
}

func (b *Binding[R]) checkOwner(userID int64, clientID string) error {
	if b.UserID != userID {
		return core.PlaybackSessionViewerClash
	}
	if b.ClientID != clientID {
		return core.PlaybackSessionClientClash
	}
	return nil
}

func (t *BindingTable[R]) Get(ID string) (*Binding[R], bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[ID]
	if !ok {
		return nil, false
	}
	cp := *e
	return &cp, true
}

// Fail records a failed Decision on the binding the Decision claimed. A
// binding owned by another viewer or device is left alone.
func (t *BindingTable[R]) Fail(ID string, UserID int64, ClientID string, Key core.RatingKey, err error, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[ID]
	if !ok || e.UserID != UserID || e.ClientID != ClientID || err == nil {
		return
	}
	e.FailKey, e.FailErr, e.FailedAt, e.UpdatedAt = Key, err, now, now
}

// TakeFailure returns and clears a recent failed Decision for this viewer's
// binding and title.
func (t *BindingTable[R]) TakeFailure(ID string, UserID int64, Key core.RatingKey, now time.Time) (error, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[ID]
	if !ok || e.FailErr == nil {
		return nil, false
	}
	err, match := e.FailErr, e.UserID == UserID && e.FailKey == Key && now.Sub(e.FailedAt) < decisionFailureTTL
	if e.UserID == UserID {
		e.FailKey, e.FailErr, e.FailedAt = 0, nil, time.Time{}
	}
	if !match {
		return nil, false
	}
	return err, true
}

func (t *BindingTable[R]) Touch(ID string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.m[ID]; ok {
		e.UpdatedAt = now
	}
}

func (t *BindingTable[R]) Remove(ID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.m, ID)
}

// ForClient lists the transcode sessions of a client for a title.
func (t *BindingTable[R]) ForClient(UserID int64, ClientID string, Key core.RatingKey) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for ID, e := range t.m {
		if e.UserID == UserID && e.ClientID == ClientID && (Key == 0 || e.Key == Key) {
			out = append(out, ID)
		}
	}
	return out
}

func (t *BindingTable[R]) Expire(now time.Time, ttl time.Duration) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var gone []string
	for ID, e := range t.m {
		if now.Sub(e.UpdatedAt) > ttl {
			delete(t.m, ID)
			gone = append(gone, ID)
		}
	}
	return gone
}

// IDs lists every binding this table still holds.
func (t *BindingTable[R]) IDs() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	ids := make([]string, 0, len(t.m))
	for id := range t.m {
		ids = append(ids, id)
	}
	return ids
}

// ByPlayID returns the transcode session ids fed by a playback session.
func (t *BindingTable[R]) ByPlayID(PlayID string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var ids []string
	for ID, e := range t.m {
		if e.PlayID == PlayID && e.Started {
			ids = append(ids, ID)
		}
	}
	return ids
}

// ---------------------------------------------------------------------------
// Session store host contracts. Implementations live in internal/sessions;
// the app wires them through Sessions (SessionRuntime). Value types shared
// across the boundary are defined in this file; sessions aliases them.

// PlaybackOwners is the v39 playback owner history.
type PlaybackOwners interface {
	Bind(user int64, client string, key core.RatingKey, id, playID string, decision bool, now time.Time)
	BindFor(surface string, user int64, client string, key core.RatingKey, id, playID string, decision bool, now time.Time)
	Stale(user int64, client string, key core.RatingKey, id string) bool
	StaleFor(surface string, user int64, client string, key core.RatingKey, id string) bool
	Expire(now time.Time, ttl time.Duration)
}

// Lifecycle serializes playback lifecycle operations per key.
type Lifecycle interface {
	Acquire(ctx context.Context, key string) (func(), error)
	References(key string) int
}

// DecisionArms records armed playback decisions per owner and title.
type DecisionArms interface {
	Expire(now time.Time)
	Arm(ctx context.Context, pr DecisionOwner, key core.RatingKey)
	Rearm(ctx context.Context, pr DecisionOwner, key core.RatingKey) bool
	Armed(pr DecisionOwner, key core.RatingKey) bool
	Disarm(ctx context.Context, pr DecisionOwner, key core.RatingKey)
	Current(pr DecisionOwner, key core.RatingKey) bool
	// Stopped reports that pr.Generation of key was ended by a player stop.
	Stopped(ctx context.Context, pr DecisionOwner, key core.RatingKey) bool
	Refresh(now time.Time)
	ClearOwn()
}

// StartGuard watches stalled playback starts and start hints.
type StartGuard interface {
	Observe(tid, state string, offset, ahead time.Duration, now time.Time) bool
	Forget(tid string)
	Remember(k StartHintKey, now time.Time)
	BaseOnly(k StartHintKey, now time.Time) bool
	Expire(now time.Time)
}

// PlayQueues is the play-queue store.
type PlayQueues interface {
	Close(context.Context) error
	Preallocate(keys []core.RatingKey) ([]QueueItem, error)
	CreateWith(userID int64, clientID string, keys []core.RatingKey, now time.Time, fn func(q *PlayQueue)) (PlayQueue, error)
	With(id, userID int64, now time.Time, fn func(q *PlayQueue)) (PlayQueue, bool)
	Get(id, userID int64) (PlayQueue, bool)
	SelectItem(userID, itemID int64)
	Expire(now time.Time, ttl time.Duration)
	AddItems(q *PlayQueue, keys []core.RatingKey, pre []QueueItem, next bool)
	Forget(id int64)
	DropCache()
	Reshuffle(q *PlayQueue, shuffled bool)
	Take(id, userID int64, clientID string, now time.Time) (PlayQueue, bool)
	Configure(now func() time.Time, persistence *PlayQueuePersistence)
	Persistent() bool
	Len() int
	FollowingPlayable(userID int64, client string, key core.RatingKey, playable func(core.RatingKey) bool) core.RatingKey
	TimelineQueue(user int64, client string, key core.RatingKey, raw string, present bool) (core.RatingKey, int64)
	ActiveQueueRole(userID int64, clientID string, key core.RatingKey, maxAge time.Duration) (role int, previous core.RatingKey, itemID int64)
}

// VersionFlows stores version-picker flow snapshots.
type VersionFlows interface {
	Call(ctx context.Context, k VersionFlowKey, vs []core.ReleaseVariant, mode int, now time.Time, ttl time.Duration) (VersionSnapshot, error)
	Run()
}

// DownloadQueueStore is the download-queue store.
type DownloadQueueStore interface {
	QueueFor(UserID int64, ClientID string, create bool) *DownloadQueue
	QueueByID(ID, UserID int64, ClientID string) *DownloadQueue
	Add(q *DownloadQueue, u *core.User, t core.Title, caps core.ClientCaps, burn bool, admit func() (booking core.DownloadBooking, refusal string)) *DownloadItem
	StartReady(ctx context.Context, perUser int, allowed func(*core.User) bool) []DownloadStart
	FinishRun(*DownloadItem)
	Expire(now time.Time, expiry time.Duration) []string
	StopForRestart()
	Remove(q *DownloadQueue, ids []int64) []*DownloadItem
	BeginRestart(q *DownloadQueue, ids []int64) (items []*DownloadItem, paths []string, conflict bool)
	FinishRestart(it *DownloadItem, booking core.DownloadBooking, refusal string)
	CancelItem(it *DownloadItem) string
	Fail(ctx context.Context, it *DownloadItem, message string)
	Lock()
	Unlock()
	WakeDownloads()
	AllItems() []*DownloadItem
	Prepared(ctx context.Context, it *DownloadItem, info core.MediaInfo) bool
	Progress(ctx context.Context, it *DownloadItem, fraction float64)
	Complete(ctx context.Context, it *DownloadItem, path string, size int64, now time.Time) bool
}

// VariantIDs assigns stable ids to release variants.
type VariantIDs interface {
	IDFor(key core.RatingKey, releaseID string) int64
	IDsFor(ctx context.Context, refs []VariantRef) (map[VariantRef]int64, error)
	ReadIDs(ctx context.Context, refs []VariantRef) (map[VariantRef]int64, error)
	Lookup(id int64) (VariantRef, bool)
	Start(ctx context.Context, wg *sync.WaitGroup)
	Flush(ctx context.Context) error
	Prune(ctx context.Context, liveIDs []int64, liveRefs []VariantRef) (int64, error)
}

// DownloadJob runs one download preparation.
type DownloadJob interface {
	Run(ctx context.Context, q DownloadRequest) (string, int64, error)
}

// DownloadQueuePersistence persists the download queue.
type DownloadQueuePersistence interface {
	Retain(path string, ready time.Time)
	Save() error
	Load(ctx context.Context)
	Run(ctx context.Context)
}

// Estimator is the non-resolving playback surface for detail pages.
type Estimator interface {
	Estimate(context.Context, *core.Title, core.ClientCaps) core.MediaInfo
	SessionFor(int64, string, core.RatingKey) (*core.PlaySession, bool)
}

// Estimate returns an existing source's media information or a virtual
// estimate. It never prepares or resolves a release.
func Estimate(ctx context.Context, playback Estimator, viewer *core.Viewer, clientID string, title *core.Title, caps func() core.ClientCaps) (core.MediaInfo, *core.PlaySession) {
	if playback == nil {
		return core.MediaInfo{Estimated: true, Duration: title.Runtime}, nil
	}
	if viewer != nil {
		if ps, ok := playback.SessionFor(viewer.ID, clientID, title.Key); ok && ps != nil {
			return ps.Info, ps
		}
	}
	return playback.Estimate(ctx, title, caps()), nil
}

// PlaybackDeliveredSession reports whether an encoder session has delivered playable output.
type PlaybackDeliveredSession interface {
	PlaybackDelivered() bool
}

// FacetFilterCatalog filters a facet within a library filter.
type FacetFilterCatalog interface {
	FacetFilter(ctx context.Context, f Filter, facet string) ([]FacetValue, error)
}

// PlaybackActivityStore is the broker's active session-list store.
type PlaybackActivityStore interface {
	HasActivity(id string) bool
	EnsureActivity(id string, key int)
	UpsertActivity(id string, fn func(*PlaybackActivity)) PlaybackActivity
	RemoveActivity(id string) (PlaybackActivity, bool)
	ListActivities() []PlaybackActivity
	ExpireActivities(now time.Time, ttl time.Duration) []PlaybackActivity
}

// SegmentedEncoder is the universal segmented transcode session interface.
type SegmentedEncoder interface {
	StartSegmentedHLS(ctx context.Context, viewer *core.User, playID, id string, req core.HLSRequest) (core.HLSSession, error)
	SegmentedHLSSession(id string) (core.HLSSession, bool)
	StopSegmentedHLS(id string) bool
}

// MediaOwnerLiveness reports whether the playback binding still owns an output.
type MediaOwnerLiveness interface {
	MediaOwnerAlive() bool
}

// EncoderRetirer begins retirement of a specific output instance. A successful
// call seals the output for retirement without waiting for its resources.
type EncoderRetirer interface {
	RetireEncoder() error
}

// ContextEncoderRetirer allows hosts with remote encoders to honor the
// caller's deadline while sealing the exact output.
type ContextEncoderRetirer interface {
	RetireEncoderContext(context.Context) error
}

// EncodedMediaForwarder forwards media requests to a distributed encoder owner.
type EncodedMediaForwarder interface {
	ForwardEncodedMedia(w http.ResponseWriter, r *http.Request, id string) bool
}

// GrantMediaForwarder forwards grant-authorized media requests to a distributed encoder owner.
type GrantMediaForwarder interface {
	ForwardGrantMedia(w http.ResponseWriter, r *http.Request, id string) bool
}

// EncoderBindingStore persists distributed encoder bindings across cluster nodes.
type EncoderBindingStore interface {
	PlexHLSDistributed(id string) bool
	SavePlexBinding(ctx context.Context, id string, raw []byte) error
	LoadPlexBinding(ctx context.Context, id string) ([]byte, error)
}

// EncoderBindingDeleter removes a distributed encoder binding.
type EncoderBindingDeleter interface {
	DeleteBinding(ctx context.Context, id string) error
}

// FailedStartRecorder records a stalled or failed playback start against a source session.
type FailedStartRecorder interface {
	NoteFailedStart(sessionID, reason string)
}

// PlaybackStartOffsetRecorder records where a delivery starts in the client's
// timeline for first-picture accounting. A negative offset marks an unknown origin.
type PlaybackStartOffsetRecorder interface {
	NotePlaybackStartOffset(sessionID string, offset time.Duration)
}

// PlaybackDecisionTracks binds a completed decision response to its source
// and retains the selected track facts if the client explicitly stops it.
type PlaybackDecisionTracks interface {
	NoteDecisionTracks(context.Context, *PlaySession, string, string, bool)
	RememberStoppedDecisionTracks(context.Context, string, string, string)
}

// SourceRestorer restores a PlaySession snapshot on a node after failover.
type SourceRestorer interface {
	RestoreSource(context.Context, string, core.PlaySession) error
}

// WarmProbeControl settles or triggers detail warm-up probes on a Playback manager.
type WarmProbeControl interface {
	ParitySettlePending(context.Context) error
	ParitySettleWarm(context.Context, *core.Viewer, core.RatingKey, core.ClientCaps) error
	ParityProbeNow(context.Context, *core.Viewer, core.RatingKey, core.ClientCaps) error
}

// ProgressiveFailureSession reports whether a progressive stream failed.
type ProgressiveFailureSession interface {
	ProgressiveFailed() bool
}

// SegmentDurationSession reports the segment duration of an HLS session.
type SegmentDurationSession interface {
	SegmentDuration() time.Duration
}

// TouchableSession refreshes an active transcode session's idle timer.
type TouchableSession interface {
	Touch()
}

// EncoderStatusSession reports live encoder status metrics.
type EncoderStatusSession interface {
	EncoderStatus() *core.EncoderStatus
}

// Optional live-delivery views of an HLS session: a frontend that reports
// what a session is actually sending (Plex /status/sessions) reads them.
type (
	DecisionSession      interface{ Decision() Decision }
	DeliveryInfoSession  interface{ Info() MediaInfo }
	ProtocolSession      interface{ Protocol() string }
	ContainerSession     interface{ Container() string }
	HWAcceleratedSession interface{ HWAccelerated() bool }
)

// ProtocolStopper stops all active sessions for a frontend protocol.
type ProtocolStopper interface {
	StopProtocol(ctx context.Context, protocol Protocol) error
}

// SessionRuntime provides the session-backed stores, source preparation,
// stream bindings, and playback/transcoder runtime for protocol adapters.
type SessionRuntime interface {
	HasBroker() bool
	SegmentedEncoder() SegmentedEncoder
	Playback() Playback
	Transcoder() Transcoder
	Downloads() DownloadRemuxer
	SetDownloads(DownloadRemuxer)
	LatestDecision(key core.RatingKey) (core.DecisionTrace, bool)
	DB() *sql.DB
	Cluster() ClusterNode
	SessionHeartbeat() time.Duration
	PlaybackOwners() PlaybackOwners
	LifecycleGates() Lifecycle
	NewDecisionArms(ctx context.Context, db *sql.DB, now func() time.Time, node string, log *slog.Logger, wg *sync.WaitGroup) DecisionArms
	NewStartGuard() StartGuard
	NewPlayQueues() PlayQueues
	NewVersionFlows(ctx context.Context, db *sql.DB) VersionFlows
	NewDownloadQueueStore() DownloadQueueStore
	NewVariantIDs(db *sql.DB, now func() time.Time) VariantIDs
	NewDownloadJob(playback Playback, remuxer DownloadRemuxer) DownloadJob
	NewDownloadQueuePersistence(queue DownloadQueueStore, db *sql.DB, artifacts DownloadRemuxer, log *slog.Logger, expiry func() time.Duration, storageID func() string, users func(context.Context) ([]core.User, error)) DownloadQueuePersistence
	AwaitKindSource(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (context.Context, error)
	PrepareSource(ctx context.Context, viewer *core.User, key core.RatingKey, caps core.ClientCaps, release string, exact bool, wait time.Duration) (*core.PlaySession, error)
	PartSource(viewer int64, client string, key core.RatingKey, release string) PartSource
	ServePartSource(w http.ResponseWriter, r *http.Request, sourceID string)
	ObserveStart(ctx context.Context, source HLSSession, id string) (StartObservation, bool)
	ActivityStore() PlaybackActivityStore
	BindStream(context.Context, SessionAccess, StreamBinding) (int64, error)
	ResolveStream(context.Context, SessionAccess, int64) (StreamBinding, error)
	OpenSidecar(context.Context, SessionAccess, auth.Acceptance, int64) (io.ReadCloser, core.StreamInfo, error)
	NotePlexEncoder(id string, format StreamFormat, decision core.Decision, offset time.Duration)
	PlexSessionForPlayback(ctx context.Context, a SessionAccess, item core.RatingKey, playbackID, transcodeID string) (string, error)
	PlexSessionForSource(ctx context.Context, a SessionAccess, item core.RatingKey, playID string) (string, error)
	PlexSessionSource(id string) (string, bool)
	ReportProgress(ctx context.Context, a SessionAccess, item core.RatingKey, t Timeline) error
	StopPlayback(ctx context.Context, playID string) bool
	StopProtocol(ctx context.Context, protocol Protocol) error
	RecordAuthorizedSubtitleIntent(ctx context.Context, viewer int64, key core.RatingKey, manual bool) error
	ConfirmAdmission(ctx context.Context, viewer *core.Viewer, remote bool) (*core.Viewer, error)
}

// PlanAdmission is the source and the version and track selections for one
// Plex plan. Plan makes the direct, remux, or transcode decision from them.
// Open publishes that decision. The adapter renders it and does not decide again.
type planAdmissionKey struct{}

// WithPlanAdmission attaches the prepared source for one Plex Plan call.
func WithPlanAdmission(ctx context.Context, admit func(context.Context) (PlanAdmission, error)) context.Context {
	if admit == nil {
		return ctx
	}
	return context.WithValue(ctx, planAdmissionKey{}, admit)
}

// PlanAdmissionFrom returns the admission callback WithPlanAdmission attached.
func PlanAdmissionFrom(ctx context.Context) (func(context.Context) (PlanAdmission, error), bool) {
	admit, ok := ctx.Value(planAdmissionKey{}).(func(context.Context) (PlanAdmission, error))
	return admit, ok && admit != nil
}

type streamServe struct {
	remote bool
	format string
}

type streamServeKey struct{}

// WithStreamServe carries the request's remote bit and subtitle format into
// ResolveStream and OpenSidecar without changing their signatures.
func WithStreamServe(ctx context.Context, remote bool, format string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, streamServeKey{}, streamServe{remote: remote, format: format})
}

// StreamServeFrom returns the remote bit and subtitle format WithStreamServe attached.
func StreamServeFrom(ctx context.Context) (remote bool, format string) {
	if ctx == nil {
		return false, ""
	}
	v, _ := ctx.Value(streamServeKey{}).(streamServe)
	return v.remote, v.format
}

// OutputDecision reuses a decision for the same delivery target. An original
// file decision must be negotiated against the output player before conversion.
func OutputDecision(dec core.Decision, reconsider func() core.Decision) core.Decision {
	if dec.Kind == core.DecisionDirectPlay {
		return reconsider()
	}
	return dec
}

var OutputStopped = core.OutputStopped

// ResumeHLSStart attempts to reuse the output's published seek opening.
func ResumeHLSStart(output HLSSession) bool {
	resumable, ok := output.(HLSStartResumer)
	return ok && resumable.ResumeHLSStart()
}

type hlsHeaderRecoveryWaiter interface {
	WaitHLSHeaderRecovery(context.Context) (bool, error)
}

// WaitHLSHeaderRecovery waits for a pending header recovery on an active HLS
// output. It returns false when there is no recovery to wait for or the output
// does not support recovery waits.
func WaitHLSHeaderRecovery(ctx context.Context, output HLSSession) (bool, error) {
	recovery, ok := output.(hlsHeaderRecoveryWaiter)
	if !ok {
		return false, nil
	}
	return recovery.WaitHLSHeaderRecovery(ctx)
}

// NotifyTranscodeActivity forwards timeline state to an active output. It is
// deliberately a no-op for transcoders and outputs without this capability.
func NotifyTranscodeActivity(transcoder core.Transcoder, id, state string) {
	if transcoder == nil {
		return
	}
	if output, ok := transcoder.Session(id); ok {
		if activity, ok := output.(core.SessionActivity); ok {
			activity.PlaybackState(state)
		}
	}
}

// Version flow modes for VersionFlows.Call.
const (
	VersionRead = iota
	VersionOffer
	VersionFreeze
	VersionEnd
	VersionTouch
)

// MaxPlayQueues bounds the play-queue store.
const MaxPlayQueues = 2000

// VersionPreplayTTL bounds a version flow's preplay snapshot.
const VersionPreplayTTL = 90 * time.Second

const (
	VariantIDBase  = 9_000_000_000_000_000
	VariantIDSpace = 7_199_254_740_990 // ids stay below 2^53
)

// VariantHash is the stable hash slot for a variant id.
func VariantHash(key core.RatingKey, releaseID string) int64 {
	h := fnv.New64a()
	h.Write([]byte(strconv.FormatInt(int64(key), 10) + "/" + releaseID))
	return VariantIDBase + int64(h.Sum64()%VariantIDSpace) + 1
}

// PostPlayRow is a viewer-scoped set of ranked recommendations.
// The presentation and protocol-specific identifiers belong to the
type PostPlayRow struct {
	Purpose core.RowPurpose
	Items   []core.Title
}

// DiscoveryCandidate contains a source row's neutral purpose and item candidates.
type DiscoveryCandidate struct {
	Index   int
	Purpose core.RowPurpose
	Items   []core.Title
}

// SearchSources are the parts of search every frontend shares: the
// catalogue (with the owner's availability rules applied), natural-language
// search, the viewer's affinity and collection readings. The app builds one
// set; each frontend adds only its own visibility, so a query finds the same
// titles in the same order on Plex, Jellyfin, Emby and the rest.
type SearchSources struct {
	Catalog      func(context.Context, string, []core.MediaType, int) ([]core.Title, error)
	PeopleTitles func(context.Context, *core.User, string, int) ([]core.Title, error)
	Natural      func(context.Context, *core.User, string, int) ([]core.Title, bool)
	Familiar     func(context.Context, *core.User, []core.RatingKey) map[core.RatingKey]int
	Vibe         VibeSource
	// Details reads in full the titles a candidate search returned partial
	// (core.SearchCandidates). Nil leaves every search reading its results
	// in full.
	Details func(context.Context, []core.Title) ([]core.Title, error)
}

// SearchResults retains whether an optional collection source handled the query.
// A handled empty result must not fall back to keyword search.
type SearchResults struct {
	Collection       *core.Collection
	Items            []core.Title
	CollectionSearch bool
	// AIItems is the leading prefix of Items produced by descriptive AI search.
	AIItems int
}

// IssuedTrackIdentity is the selection resolvePlaySelection already holds
// after the Plex adapter has accepted a stream ID from the item-scoped
// issued registry. Positions are indexes into the full MediaInfo.Streams
// slice from that issuance. They are not StreamInfo.Index values and they
// are not audio-only ordinals.
//
// TranslatePlexTrackIdentity does not look up stream IDs, does not see the
// item, and does not authorize a caller-built StreamInfo. Copy Audio and
// Subtitle only from a registry reference whose item is the one being played.
//
// AudioSet must equal AudioPosition >= 0, which is how the play resolver
// derives audio set-ness. Pass AudioPosition -1 and AudioSet false when the
// client omitted audio. The zero value is not an omission.
//
// SubtitleSet false is omission. SubtitleSet true with a nil subtitle and
// position -1 is explicit subtitle-off. A nil subtitle with SubtitleSet true
// and any other position, including an out-of-range or wrong-type slot, is a
// legacy position-only choice and is preserved.
//
// The translator does not retain either pointer and does not pin a source.
type IssuedTrackIdentity struct {
	Audio            *core.StreamInfo
	AudioPosition    int
	AudioSet         bool
	Subtitle         *core.StreamInfo
	SubtitlePosition int
	SubtitleSet      bool
}

// TrackSelection holds positions in MediaInfo.Streams, not StreamInfo.Index.
// Set flags distinguish an omitted selection from position zero, and an
// explicit subtitle-off selection (-1) from an omitted subtitle choice.
type TrackSelection struct {
	Audio, Subtitle       int
	AudioSet, SubtitleSet bool
}

// TrackPreferenceSource supplies persisted viewer rules and show choices.
type TrackPreferenceSource interface {
	Select(context.Context, int64, core.RatingKey, core.MediaInfo, string) (trackprefs.Selection, error)
	GetRules(context.Context, int64) (trackprefs.Rules, error)
}

type ExtrasSource interface {
	Enabled() bool
	List(context.Context, *core.Title, string) ([]ExtraClip, error)
}

// CinemaReadiness is an optional ExtrasSource capability: it reports whether
// a trailer can be served now, so cinema intros only queue playable clips.
type CinemaReadiness interface {
	CinemaReady(context.Context, core.RatingKey) bool
}

// FamiliarSource is a watch-state store that can report a viewer's
// history with titles (state.State).
type FamiliarSource interface {
	Familiar(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]int, error)
}

// VibeSource returns a viewer-scoped ephemeral collection and candidate items.
type VibeSource interface {
	VibeCollection(context.Context, *core.User, string) (*core.Collection, []core.Title, bool, error)
}

// HomeCandidate carries neutral row placement information. Index identifies
// the producer's candidate without exposing its wire representation.
type HomeCandidate struct {
	Index       int
	Purpose     core.RowPurpose
	Promoted    bool
	InLibraries bool
}

// HomeAssembly owns row inclusion, deduplication and ordering while adapters
// supply rendered projections and preserve their exact producer sidecars.
// Report records layout facts at paint time. Layout receives those facts and
// must not read the wire value again.
type HomeAssembly[P any] struct {
	Render      func(core.Hub) P
	Identity    func(P) string
	Report      func(P) (core.Hub, core.NeutralHomeRow)
	Continue    func() (core.Hub, P)
	Playlists   func() (P, bool)
	Discovery   func() []core.Hub
	Live        func() (P, bool)
	LiveRows    func() []P
	InLibraries func(core.Hub) bool
	Keep        func(P) bool
	Layout      func([]P, []core.Hub, []core.NeutralHomeRow) []P
}

func (a HomeAssembly[P]) Rows(hubs []core.Hub, includeContinue, promotedOnly, includePlaylists bool, purpose func(core.Hub) core.RowPurpose) ([]P, map[string]core.Hub) {
	var out []P
	var layoutHubs []core.Hub
	var neutral []core.NeutralHomeRow
	served := map[string]core.Hub{}
	appendRow := func(row P, source core.Hub, key string, record bool) {
		out = append(out, row)
		var hub core.Hub
		var fact core.NeutralHomeRow
		if a.Report != nil {
			hub, fact = a.Report(row)
		}
		layoutHubs = append(layoutHubs, hub)
		neutral = append(neutral, fact)
		if record {
			served[key] = source
		}
	}
	candidates := make([]HomeCandidate, len(hubs))
	for i, hub := range hubs {
		candidates[i] = HomeCandidate{Index: i, Purpose: purpose(hub), Promoted: hub.Promoted, InLibraries: a.InLibraries(hub)}
	}
	var projected P
	AssembleHome(candidates, includeContinue, promotedOnly, "home.continue", func() {
		hub, row := a.Continue()
		appendRow(row, hub, a.Identity(row), true)
	}, func(candidate HomeCandidate) string {
		projected = a.Render(hubs[candidate.Index])
		return a.Identity(projected)
	}, func(candidate HomeCandidate) {
		appendRow(projected, hubs[candidate.Index], a.Identity(projected), true)
	})
	if includePlaylists {
		if row, ok := a.Playlists(); ok {
			appendRow(row, core.Hub{}, "", false)
		}
	}
	for _, hub := range a.Discovery() {
		appendRow(a.Render(hub), hub, hub.ID, true)
	}
	if a.LiveRows != nil {
		for _, row := range a.LiveRows() {
			appendRow(row, core.Hub{}, "", false)
		}
	} else if a.Live != nil {
		if row, ok := a.Live(); ok {
			appendRow(row, core.Hub{}, "", false)
		}
	}
	if a.Keep != nil {
		kept := make([]P, 0, len(out))
		keptHubs := make([]core.Hub, 0, len(out))
		keptNeutral := make([]core.NeutralHomeRow, 0, len(out))
		for i, row := range out {
			if !a.Keep(row) {
				continue
			}
			kept = append(kept, row)
			keptHubs = append(keptHubs, layoutHubs[i])
			keptNeutral = append(keptNeutral, neutral[i])
		}
		out, layoutHubs, neutral = kept, keptHubs, keptNeutral
	}
	if a.Layout != nil {
		out = a.Layout(out, layoutHubs, neutral)
	}
	return out, served
}

// AssemblePostPlay looks up next-up, picks, and related rows from local
// snapshots, then projects them. Neither phase has a clock: every row the
// selection finds is projected, so the response is the same however long
// the reads take. Both phases preserve the established row order.
// Related rows render as one batch so shelves share their fact reads.
func AssemblePostPlay[P any](ctx context.Context, selection PostPlaySelection, viewer *core.User, key core.RatingKey, count int,
	next func(context.Context) (core.RatingKey, P, bool), picks func(context.Context, PostPlayRow) (P, bool), render func(context.Context, []core.Hub) []P) ([]P, error) {
	lookupCtx, cancelLookup := core.WithDetailEnrichment(ctx)
	defer cancelLookup()
	var reads sync.WaitGroup
	var prepareRelated func(map[core.RatingKey]bool) ([]core.Hub, error)
	if selection != nil {
		reads.Go(func() {
			prepareRelated = selection.PrepareRelatedRows(lookupCtx, viewer, count)
		})
	}

	var out []P
	seen := map[core.RatingKey]bool{key: true}
	nextKey, nextRow, ok := next(lookupCtx)
	if ok && lookupCtx.Err() == nil {
		out = append(out, nextRow)
		seen[nextKey] = true
	}
	if selection == nil {
		return out, nil
	}
	row := selection.Row(lookupCtx, viewer, count, seen)
	reads.Wait()
	related, err := prepareRelated(seen)
	cancelLookup()
	if ctx.Err() != nil {
		return out, err
	}

	renderCtx, cancelRender := core.WithDetailEnrichment(ctx)
	defer cancelRender()
	var relatedRows []P
	var paints sync.WaitGroup
	if len(related) > 0 {
		paints.Go(func() {
			relatedRows = render(renderCtx, related)
		})
	}
	if len(row.Items) > 0 {
		projected, ok := picks(renderCtx, row)
		if ok && renderCtx.Err() == nil {
			out = append(out, projected)
		}
	}
	paints.Wait()
	return append(out, relatedRows...), err
}

// ---------------------------------------------------------------------------
// Experience host contracts. Selector implementations live in
// internal/experience; adapters build them through Host.Experience
// constructors from the option value types below and call the selector
// interfaces. Generic home/postplay assembly orchestrates only these
// contracts, so it lives here like the generic session tables.

// Recent loads recently added and recently viewed rows.
type Recent interface {
	Added(ctx context.Context, viewer *core.User, kind core.MediaType, count int, browse func(context.Context, core.BrowseQuery) (core.Page, error)) ([]core.Title, bool, error)
	Viewed(ctx context.Context, viewer *core.User, libraryID int, history func(context.Context, int64, time.Time, int) ([]core.HistoryEntry, error), titles func(context.Context, []core.RatingKey) []core.Title, libraryFor func(core.MediaType) (int, bool)) ([]core.Title, error)
}

// RecentOptions configures a Recent selector.
type RecentOptions struct {
	Visibility   Visibility
	Unrestricted func(*core.User) bool
}

// DetailRelated loads detail-page related rows.
type DetailRelated interface {
	SourceVisible(ctx context.Context, viewer *core.User, key core.RatingKey) bool
	Rows(ctx context.Context, viewer *core.User, key core.RatingKey, count int) ([]core.Hub, error)
}

// DetailRelatedOptions configures a DetailRelated selector.
type DetailRelatedOptions struct {
	Source     core.Recommender
	Visibility Visibility
	Get        func(context.Context, core.RatingKey) (*core.Title, error)
}

// StoreTimeline persists one timeline report through the host writer and
// restores continuation only when persistence changed.
func StoreTimeline(ctx context.Context, writer TimelineWriter, now func() time.Time, restoreContinue func(context.Context, int64, core.RatingKey) error, user int64, key core.RatingKey, offset, duration time.Duration, status, queue string, offline *int) (context.Context, *TimelinePersistenceResult, error) {
	result, err := writer.StoreTimeline(ctx, user, key, offset, duration, status, queue, offline)
	if err != nil {
		return ctx, nil, err
	}
	if result.Changed && (result.PlaybackState == "complete" || result.ViewOffset > time.Minute) {
		if parents, ok := writer.(ParentToucher); ok {
			_ = parents.TouchParents(ctx, user, key, now(), result.Completed)
		}
	}
	if result.Changed {
		if restore, ok := writer.(ContinueRestorer); ok {
			_ = restore.RestoreContinue(ctx, user, key)
		}
		if restoreContinue != nil {
			_ = restoreContinue(ctx, user, key)
		}
	}
	return WithTimelineStored(ctx), &result, nil
}

// EpisodeOrderGrouped is the grouped-episode-order capability selectors use.
type EpisodeOrderGrouped interface {
	Grouped(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
}

// OwnedEpisodePageReader loads viewer-visible owned episodes for a batch of shows.
type OwnedEpisodePageReader interface {
	OwnedEpisodesPage(context.Context, *Viewer, []RatingKey) (map[RatingKey][]Title, error)
}

// ProgressReleaseFactsBatch prepares catalogue facts for a page of series.
type ProgressReleaseFactsBatch interface {
	WithProgressReleaseFacts(context.Context, []RatingKey) context.Context
}

// EpisodeBatch loads episode batches with watch state.
type EpisodeBatch interface {
	Load(ctx context.Context, viewer *core.User, ts []core.Title, selectionOnly bool) (map[core.RatingKey][]core.Title, map[core.RatingKey]core.WatchStatus)
}

// EpisodeBatchOptions configures an EpisodeBatch.
type EpisodeBatchOptions struct {
	// WatchKeys, when non-nil, covers persisted watches and pending edits.
	// Callers that only need the viewed badge can skip other watch rows.
	WatchKeys    map[RatingKey]bool
	Catalog      core.Catalog
	State        core.State
	EpisodeOrder EpisodeOrderGrouped
}

// ContinueDeck selects on-deck episodes per show.
type ContinueDeck interface {
	Prepare(ctx context.Context, shows []core.RatingKey) context.Context
	Select(ctx context.Context, show core.RatingKey) (*core.Title, map[core.RatingKey]core.WatchStatus)
}

// ContinueDeckOptions configures a ContinueDeck.
type ContinueDeckOptions struct {
	LoadStoredHome      func(context.Context, []core.RatingKey) (map[core.RatingKey][]core.Title, map[core.RatingKey]core.WatchStatus, bool)
	PrepareOrder        func(context.Context, []core.RatingKey) context.Context
	Load                func(context.Context, []core.RatingKey) (map[core.RatingKey][]core.Title, map[core.RatingKey]core.WatchStatus)
	Order               func(context.Context, core.RatingKey, []core.Title) ([]core.Title, error)
	Hydrate             func(context.Context, []core.RatingKey) []core.Title
	Unavailable         func(context.Context, *core.Title) bool
	PrepareAvailability func(context.Context, []core.Title) func(*core.Title) bool
	PrepareFallback     func(context.Context, []core.RatingKey) context.Context
	Fallback            func(context.Context, core.RatingKey, []core.Title, bool) (*core.Title, map[core.RatingKey]core.WatchStatus)
}

// Continue loads continue-watching and on-deck rows.
type Continue interface {
	WithoutFilter() Continue
	InProgress(ctx context.Context, viewer *core.User, t core.MediaType, limit int) ([]core.Title, map[core.RatingKey]core.WatchStatus)
	Row(ctx context.Context, viewer *core.User, kind core.MediaType, limit int) ([]core.Title, map[core.RatingKey]core.WatchStatus)
	Shelf(ctx context.Context, viewer *core.User, kind core.MediaType, limit int) ([]core.Title, map[core.RatingKey]core.WatchStatus, bool)
}

// ContinuePageSource prepares a bounded page after applying row admission.
type ContinuePageSource interface {
	AdmittedPage(context.Context, *User, int, func([]Title, map[RatingKey]WatchStatus) []Title) ([]Title, map[RatingKey]WatchStatus)
}

// ContinueOptions configures a Continue selector.
type ContinueOptions struct {
	IndexedHome         func(context.Context) bool
	PreloadRatings      func(context.Context, *core.User, []core.Title) context.Context
	ShowOnDeck          func(context.Context, core.RatingKey) (*core.Title, map[core.RatingKey]core.WatchStatus)
	WithOnDeckContext   func(context.Context, []core.RatingKey) context.Context
	PrepareShowOnDeck   func(context.Context, []core.RatingKey) context.Context
	PrefetchTitles      func(context.Context, []core.RatingKey)
	Filter              func(context.Context, *core.User, []core.Title) []core.Title
	State               core.State
	EpisodeOrder        EpisodeOrderGrouped
	Now                 func() time.Time
	Grandchildren       func(context.Context, core.RatingKey) ([]core.Title, error)
	NextEpisode         func(context.Context, core.RatingKey) (*core.Title, error)
	NextEpisodes        func(context.Context, []core.RatingKey) (map[core.RatingKey]*core.Title, error)
	Listed              func(context.Context, []core.Title) []core.Title
	PrepareVisibility   func(context.Context, *core.User, []core.Title) context.Context
	Visible             func(context.Context, *core.User, *core.Title) bool
	SameDayUnavailable  func(context.Context, *core.Title) bool
	PrepareAvailability func(context.Context, []core.Title) func(*core.Title) bool
	GetTitles           func(context.Context, []core.RatingKey) []core.Title
	SectionAllowed      func(*core.User, core.MediaType) bool
	OnError             func(error)
	FavoriteShowsFor    func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	Unrestricted        func(*core.User) bool
}

// RowSelection filters one hub row's items for a viewer.
type RowSelection interface {
	Items(ctx context.Context, viewer *core.User, row core.Hub) []core.Title
}

// RowSelectionOptions configures a RowSelection.
type RowSelectionOptions struct {
	Visibility          Visibility
	PrioritizeAvailable func(context.Context, []core.Title) []core.Title
	SameDayUnavailable  func(context.Context, *core.Title) bool
}

// HomeSelection loads home rows from a recommender.
type HomeSelection interface {
	Rows(ctx context.Context, viewer *core.User, hc core.HubContext, typ core.MediaType, count int) ([]core.Hub, error)
	Filter(ctx context.Context, viewer *core.User, hubs []core.Hub) []core.Hub
}

// HomeSelectionOptions configures a HomeSelection.
type HomeSelectionOptions struct {
	Source     core.Recommender
	Visibility Visibility
	Restricted bool
}

// ScopedCollection reads collections through viewer policy.
type ScopedCollection interface {
	Items(ctx context.Context, viewer *core.User, key core.RatingKey, deviceClass string) ([]core.Title, error)
	Get(ctx context.Context, viewer *core.User, key core.RatingKey, device string, count bool) (*core.Collection, error)
	Counts(ctx context.Context, viewer *core.User, collections []core.Collection, device string) []core.Collection
	Page(ctx context.Context, viewer *core.User, collection *core.Collection, key core.RatingKey, device string, offset, size int) (core.Page, error)
	Placeholder(ctx context.Context, viewer *core.User, key core.RatingKey, requested *core.RatingKey, device string) (*core.Title, core.RatingKey, error)
}

// ScopedCollectionOptions configures a ScopedCollection.
type ScopedCollectionOptions struct {
	Collections    core.Collections
	Visibility     Visibility
	Now            func() time.Time
	Unrestricted   func(*core.User) bool
	TitleAllowed   func(context.Context, *core.User, *core.Title) bool
	PreloadRatings func(context.Context, *core.User, []core.Title) context.Context
	Openable       func(context.Context, *core.User, []core.Title) []core.Title
}

// PlaylistSelection reads and expands playlists.
type PlaylistSelection interface {
	Get(ctx context.Context, viewer *core.User, key core.RatingKey) (*core.Playlist, error)
	Expand(ctx context.Context, viewer *core.User, key core.RatingKey) ([]core.RatingKey, error)
}

// PlaylistSelectionOptions configures a PlaylistSelection.
type PlaylistSelectionOptions struct {
	Playlists     core.Playlists
	Collections   core.Collections
	Visibility    Visibility
	Children      func(context.Context, core.RatingKey) ([]core.Title, error)
	Grandchildren func(context.Context, core.RatingKey) ([]core.Title, error)
}

// PlaylistExpandLimit bounds playlist expansion.
const PlaylistExpandLimit = 500

// PostPlaySelection loads post-play picks and related rows.
type PostPlaySelection interface {
	PrepareRelatedRows(context.Context, *core.User, int) func(map[core.RatingKey]bool) ([]core.Hub, error)
	Row(ctx context.Context, viewer *core.User, count int, seen map[core.RatingKey]bool) PostPlayRow
	RelatedRows(ctx context.Context, viewer *core.User, count int, seen map[core.RatingKey]bool) ([]core.Hub, error)
}

// PostPlaySelectionOptions configures a PostPlaySelection.
type PostPlaySelectionOptions struct {
	Visibility   Visibility
	Unrestricted bool
	Picks        func(context.Context, int) []core.PostPlayPick
	Related      func(context.Context, int) ([]core.Hub, error)
}

// DiscoverySelection loads discovery candidates through visibility.
type DiscoverySelection interface {
	Load(ctx context.Context, viewer *core.User, limit int, load func(context.Context, int) []DiscoveryCandidate) []DiscoveryCandidate
}

// DiscoverySelectionOptions configures a DiscoverySelection.
type DiscoverySelectionOptions struct {
	Visibility   Visibility
	Unrestricted func(*core.User) bool
}

type AudioProcessing = trackprefs.AudioProcessing

// TrackPreferenceSelector applies persisted track choices beneath explicit
// client choices. (TrackPreferences in this package is the values struct.)
type TrackPreferenceSelector interface {
	Select(ctx context.Context, viewer *core.User, key core.RatingKey, info core.MediaInfo, original string, selected TrackSelection) (TrackSelection, error)
	AudioFilters(ctx context.Context, viewer *core.User, info core.MediaInfo, selected TrackSelection, processing ...AudioProcessing) ([]string, error)
	SelectScoped(ctx context.Context, viewer *core.User, key core.RatingKey, info core.MediaInfo, original string, scope TrackScope, selected TrackSelection, scopedError func(error)) (TrackSelection, error)
	ScopedLimits(ctx context.Context, viewer *core.User, scope TrackScope, opts core.DecideOptions) (core.DecideOptions, error)
}

// TrackPreferenceSelectorOptions configures a TrackPreferenceSelector.
type TrackPreferenceSelectorOptions struct {
	Source   TrackPreferenceSource
	GetTitle func(context.Context, core.RatingKey) (*core.Title, error)
}

// Search is the shared search seen through one frontend's visibility.
type Search interface {
	Find(ctx context.Context, viewer *core.User, query string, types []core.MediaType, limit int) ([]core.Title, error)
	Resolve(ctx context.Context, viewer *core.User, query string, types []core.MediaType, limit int, collections bool) (SearchResults, error)
	Keyword(ctx context.Context, viewer *core.User, query string, types []core.MediaType, limit int) ([]core.Title, error)
}

// ExperienceServices exposes experience selectors, domain sources, and
// package-level operations on Host.Experience. Implemented in
// internal/experience (*Service) and wired on Host.Experience.
type ExperienceServices interface {
	NewRecent(RecentOptions) Recent
	NewDetailRelated(DetailRelatedOptions) DetailRelated
	NewEpisodeBatch(EpisodeBatchOptions) EpisodeBatch
	NewContinueDeck(ContinueDeckOptions) ContinueDeck
	NewContinue(ContinueOptions) Continue
	NewRowSelection(RowSelectionOptions) RowSelection
	NewHomeSelection(HomeSelectionOptions) HomeSelection
	NewScopedCollection(ScopedCollectionOptions) ScopedCollection
	NewPlaylistSelection(PlaylistSelectionOptions) PlaylistSelection
	NewPostPlaySelection(PostPlaySelectionOptions) PostPlaySelection
	NewDiscoverySelection(DiscoverySelectionOptions) DiscoverySelection
	NewTrackPreferenceSelector(TrackPreferenceSelectorOptions) TrackPreferenceSelector
	SearchFor(src SearchSources, vis Visibility, unrestricted func(*core.User) bool) Search
	StatisticsDefaults(dashboard Dashboard, resources ResourceStatistics, now func() time.Time) (Dashboard, ResourceStatistics)
	MergeShareFilter(filter, share core.Filter) (core.Filter, bool)
	ArrangeHome(ctx context.Context, source core.Recommender, viewer *core.User, hc core.HubContext, section string, rows []core.Hub, candidates []core.NeutralHomeRow) ([]int, error)
	DetailExtras(ctx context.Context, source ExtrasSource, parent *core.Title, language string, wanted map[int]bool) ([]ExtraClip, error)
	DiscoverySearch(source *DiscoveryFeatures) func(context.Context, *core.User, string, int) ([]core.Title, bool)
	FamiliarFrom(st any) func(context.Context, *core.User, []core.RatingKey) map[core.RatingKey]int
	ContinueFilter(state core.State, personal func(context.Context, *core.User, []core.Title) []core.Title) func(context.Context, *core.User, []core.Title) []core.Title
	SameDayUnavailable(ctx context.Context, title *core.Title, now time.Time, filter func(context.Context, []core.Title) []core.Title, source AvailabilitySource) bool
	SeasonNextEpisode(eps []core.Title, st map[core.RatingKey]core.WatchStatus, now time.Time, unavailable func(*core.Title) bool) *core.Title
	ShowOnDeck(eps []core.Title, st map[core.RatingKey]core.WatchStatus, unavailable func(*core.Title) bool) *core.Title
	RequestDatabaseObservation(ctx context.Context) (int64, time.Duration)
	PlaybackMarkerRanges(ctx context.Context, source MarkerRanges, key core.RatingKey, info core.MediaInfo) ([]MarkerRange, error)

	CatalogSource() core.Catalog
	CollectionsSource() core.Collections
	StateSource() core.State
	PlaylistsSource() core.Playlists
	RecommenderSource() core.Recommender
	VibeSearchSource() VibeSearcher
	SearchSources() SearchSources
	FavoriteShowsForFunc() func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	FilterAvailableFunc() func(context.Context, []core.Title) []core.Title
	JudgedOnFactsFunc() func(context.Context) func(core.Title) bool
	PrioritizeAvailableFunc() func(context.Context, []core.Title) []core.Title
	EpisodeOrderSource() EpisodeOrder
	DiscoveryFeatures() *DiscoveryFeatures
	DashboardSource() Dashboard
	ResourcesSource() ResourceStatistics
	LibraryTitles() (movies, shows string)
	HomeRevision(ctx context.Context, viewer *core.User) (HomeRevision, bool, error)
	NoProviderWait(ctx context.Context) context.Context
}

// AssembleHome places the continue row at its ranked position and deduplicates
// rendered identifiers. The renderer returns the stable identifier it actually
// used; this can differ from the producer's candidate identifier.
func AssembleHome(candidates []HomeCandidate, includeContinue, promotedOnly bool, continueID string, renderContinue func(), render func(HomeCandidate) string, accept func(HomeCandidate)) {
	hasContinue := false
	for _, row := range candidates {
		if row.Purpose == core.RowPurpose("continue") {
			hasContinue = true
			break
		}
	}
	placed := false
	place := func() {
		if includeContinue && !placed {
			placed = true
			renderContinue()
		}
	}
	if !hasContinue {
		place()
	}
	seen := map[string]bool{continueID: true}
	for _, row := range candidates {
		if row.Purpose == core.RowPurpose("continue") {
			place()
			continue
		}
		if (promotedOnly && !row.Promoted) || !row.InLibraries {
			continue
		}
		id := render(row)
		if seen[id] {
			continue
		}
		seen[id] = true
		accept(row)
	}
}

// homePurpose translates producer identifiers at the Plex boundary; no wire
// context or hub identifier is included in the neutral candidate.
func HomePurpose(h core.Hub) core.RowPurpose {
	id := strings.ToLower(h.ID)
	switch {
	case id == "home.continue":
		return "continue"
	case strings.Contains(id, "upnext") || strings.Contains(id, "ondeck"):
		return "nextUp"
	case strings.Contains(id, "watchlist"):
		return "watchlist"
	case h.Type == "collection" || h.Key != 0 || strings.Contains(id, "collection"):
		return "collection"
	case strings.Contains(id, "recentlyreleased") || strings.Contains(id, "recently.released"):
		return "recentlyReleased"
	case core.IsLiveHomeSource(id) || strings.Contains(id, "livetv"):
		return "live"
	default:
		return "recommendation"
	}
}

// AudioPositionForLanguage selects the audio stream position in one
// language (the shared releasepolicy picker, so a rendered badge and
// the playback plan never disagree), or -1 when none exists.
func AudioPositionForLanguage(info core.MediaInfo, lang string) int {
	return releasepolicy.AudioPositionForLanguage(info, lang)
}

// PickAudio selects an audio stream position, or -1 when none exists.
func PickAudio(info core.MediaInfo, langs []string) int {
	if info.PreferredAudioLanguage != "" {
		langs = append([]string{info.PreferredAudioLanguage}, langs...)
	}
	// A wanted language heard only as commentary/AD is kept as a last
	// resort: any main track (default-flagged first) plays before it.
	wantedNonMain := -1
	for _, lang := range langs {
		// Within one wanted language, non-commentary/non-AD always beats
		// commentary/AD; then the best language tier wins (exact before
		// generic-want×regional before regional-want×generic); preference
		// order across languages still dominates.
		best, bestTier, bestPenalized := -1, 0, false
		for i, st := range info.Streams {
			if st.Type != "audio" {
				continue
			}
			tier := audioLanguageTier(lang, st, lang == info.PreferredAudioLanguage)
			if tier == 0 {
				continue
			}
			penalized := trackmatch.AudioRole(st) != langtag.RoleMain
			if best < 0 || (!penalized && bestPenalized) || (penalized == bestPenalized && tier > bestTier) {
				best, bestTier, bestPenalized = i, tier, penalized
			}
		}
		if best >= 0 && !bestPenalized {
			return best
		}
		if best >= 0 && wantedNonMain < 0 {
			wantedNonMain = best
		}
	}
	first, firstPenalized := -1, -1
	for i, st := range info.Streams {
		if st.Type != "audio" {
			continue
		}
		penalized := trackmatch.AudioRole(st) != langtag.RoleMain
		if st.Default && !penalized {
			return i
		}
		if !penalized && first < 0 {
			first = i
		}
		if firstPenalized < 0 {
			firstPenalized = i
		}
	}
	if first >= 0 {
		return first
	}
	if wantedNonMain >= 0 {
		return wantedNonMain
	}
	return firstPenalized
}

// ResolveSubtitle maps a stored choice onto a stream position, or -1.
func ResolveSubtitle(want *core.StreamInfo, pos int, info core.MediaInfo) int {
	if want == nil {
		if pos >= 0 && pos < len(info.Streams) && info.Streams[pos].Type == "subtitle" {
			return pos
		}
		return -1
	}
	identity := *want
	identity.Type = "subtitle"
	return trackmatch.Best(info.Streams, identity, trackmatch.Options{Position: pos, RequireUnknownSlot: true}).Position
}

// DescribeTrack exposes the host's effective track metadata to frontends.
func DescribeTrack(stream core.StreamInfo) trackmatch.EffectiveTrack {
	return trackmatch.Describe(stream)
}

// IsPartialSubtitle reports forced or signs-only subtitles.
func IsPartialSubtitle(title string, forced bool) bool {
	return trackmatch.Partial(core.StreamInfo{Type: "subtitle", Title: title, Forced: forced})
}

// ResolveAudio maps an issued audio identity onto a position in MediaInfo.Streams.
func ResolveAudio(want *core.StreamInfo, pos int, info core.MediaInfo) int {
	identity := *want
	identity.Type = "audio"
	return trackmatch.Best(info.Streams, identity, trackmatch.Options{Position: pos, RequireUnknownSlot: true}).Position
}

// UnsupportedPlexTrackIdentityError means the issued selection is not a shape
// plex resolvePlaySelection produces. Callers must handle it themselves.
// The returned TrackSelection is empty and must not be applied.
// Every value of this type matches errors.Is, whatever Reason is set.
type UnsupportedPlexTrackIdentityError struct {
	Reason string
}

func (e UnsupportedPlexTrackIdentityError) Error() string {
	if e.Reason == "" {
		return "experience: unsupported plex track identity"
	}
	return "experience: unsupported plex track identity: " + e.Reason
}

func (UnsupportedPlexTrackIdentityError) Is(target error) bool {
	switch target.(type) {
	case UnsupportedPlexTrackIdentityError, *UnsupportedPlexTrackIdentityError:
		return true
	default:
		return false
	}
}

// TranslatePlexTrackIdentity maps an issued Plex selection onto the current
// probed MediaInfo the way plex resolvePlaySelection does, before viewer
// preferences and before applySelections.
//
// A nil audio identity leaves AudioPosition unchanged, including when it is
// negative, out of range, or not an audio stream. Preferences still see a
// nonnegative legacy position as set. A non-nil audio identity is passed to
// ResolveAudio only when that position is nonnegative. An unmatched result
// is position -1 and AudioSet false so preferences can run. The identity's
// Type is not rechecked.
//
// A nil subtitle identity leaves SubtitleSet and SubtitlePosition unchanged.
// SubtitleSet false becomes position -1. A non-nil subtitle identity is
// passed to ResolveSubtitle only when SubtitleSet is true. An unmatched
// result is position -1 and SubtitleSet false. Type is not rechecked.
//
// The result positions are indexes in probed.Streams. Encoder indexes still
// come from the selected StreamInfo.Index.
func TranslatePlexTrackIdentity(issued IssuedTrackIdentity, probed core.MediaInfo) (TrackSelection, error) {
	if issued.AudioSet != (issued.AudioPosition >= 0) {
		return TrackSelection{}, UnsupportedPlexTrackIdentityError{Reason: "audio set flag does not match a nonnegative position"}
	}
	out := TrackSelection{
		Audio:       issued.AudioPosition,
		AudioSet:    issued.AudioPosition >= 0,
		Subtitle:    issued.SubtitlePosition,
		SubtitleSet: issued.SubtitleSet,
	}
	if out.AudioSet && issued.Audio != nil {
		out.Audio = ResolveAudio(issued.Audio, issued.AudioPosition, probed)
		out.AudioSet = out.Audio >= 0
	}
	if !out.SubtitleSet {
		out.Subtitle = -1
		return out, nil
	}
	if issued.Subtitle == nil {
		return out, nil
	}
	if pos := ResolveSubtitle(issued.Subtitle, issued.SubtitlePosition, probed); pos >= 0 {
		out.Subtitle = pos
	} else {
		out.Subtitle, out.SubtitleSet = -1, false
	}
	return out, nil
}

// NoopExperience returns a zero-value Experience implementation for unmounted
// or partial test servers.
func NoopExperience() Experience { return noopExperience{} }

type noopExperience struct{}

func (noopExperience) PublishedViews(context.Context) ([]View, error) { return nil, nil }

func (noopExperience) Views(context.Context, *Viewer) ([]View, error) {
	return nil, nil
}
func (noopExperience) Collections(context.Context, *Viewer, Device, CollectionQuery) (CollectionPage, error) {
	return CollectionPage{}, nil
}
func (noopExperience) NotInterested(context.Context, *Viewer, Device, PageQuery) (NotInterestedPage, error) {
	return NotInterestedPage{}, nil
}
func (noopExperience) NotInterestedItem(context.Context, *Viewer, Device, RatingKey) (NotInterestedEntry, error) {
	return NotInterestedEntry{}, ErrNotFound
}
func (noopExperience) ResolveExternal(context.Context, *Viewer, Device, ExternalRequest) (RatingKey, error) {
	return 0, ErrNotFound
}
func (noopExperience) Rows(context.Context, RowRequest) ([]Row, error) {
	return nil, nil
}
func (noopExperience) Item(context.Context, ItemRequest) (ItemDetail, error) {
	return ItemDetail{}, ErrNotFound
}
func (noopExperience) Children(context.Context, *Viewer, Device, RatingKey, ItemQuery) (Page, error) {
	return Page{}, nil
}
func (noopExperience) LibraryItems(context.Context, *Viewer, Device, string, ItemQuery) (Page, error) {
	return Page{}, nil
}
func (noopExperience) Similar(context.Context, *Viewer, Device, RatingKey, ItemQuery) (SearchPage, error) {
	return SearchPage{}, nil
}
func (noopExperience) Ancestors(context.Context, *Viewer, Device, RatingKey) ([]Title, error) {
	return nil, nil
}
func (noopExperience) Facets(context.Context, *Viewer, Device, string, string) ([]FacetValue, error) {
	return nil, nil
}
func (noopExperience) ResolveFacet(context.Context, *Viewer, Device, string, string, string) (FacetValue, error) {
	return FacetValue{}, ErrNotFound
}
func (noopExperience) PersonFacetIDs(context.Context, *Viewer, Device, RatingKey, []int64) (map[int64]string, error) {
	return nil, nil
}
func (noopExperience) NamedFacetIDs(context.Context, *Viewer, Device, RatingKey, string, []string) (map[string]string, error) {
	return nil, nil
}
func (noopExperience) Search(context.Context, *Viewer, Device, string, ItemQuery) (SearchPage, error) {
	return SearchPage{}, nil
}
func (noopExperience) UserData(context.Context, *Viewer, []RatingKey) (map[RatingKey]WatchStatus, error) {
	return nil, nil
}
func (noopExperience) SetPlayed(context.Context, *Viewer, RatingKey) error {
	return nil
}
func (noopExperience) SetUnplayed(context.Context, *Viewer, RatingKey) error {
	return nil
}
func (noopExperience) SetFavorite(context.Context, *Viewer, RatingKey, bool) error {
	return nil
}
func (noopExperience) SetNotInterested(context.Context, *Viewer, RatingKey, bool) error {
	return nil
}
func (noopExperience) SetWatchlist(context.Context, *Viewer, RatingKey, bool) error {
	return nil
}
func (noopExperience) SetEntityFavorite(context.Context, *Viewer, FavoriteRef, bool) error {
	return nil
}
func (noopExperience) EntityFavorites(context.Context, *Viewer, []FavoriteRef) (map[FavoriteRef]bool, error) {
	return nil, nil
}
func (noopExperience) ResolveEventSubject(context.Context, *Viewer, Device, FavoriteRef) (ResolvedEventSubject, error) {
	return ResolvedEventSubject{}, ErrNotFound
}
func (noopExperience) SetRating(context.Context, *Viewer, RatingKey, float64) error {
	return nil
}
func (noopExperience) SetLikes(context.Context, *Viewer, RatingKey, *bool) error {
	return nil
}
func (noopExperience) RemoveFromContinue(context.Context, *Viewer, RatingKey) error {
	return nil
}
func (noopExperience) NewRecent(RecentOptions) Recent { return nil }
func (noopExperience) NewDetailRelated(DetailRelatedOptions) DetailRelated {
	return nil
}
func (noopExperience) NewEpisodeBatch(EpisodeBatchOptions) EpisodeBatch {
	return nil
}
func (noopExperience) NewContinueDeck(ContinueDeckOptions) ContinueDeck {
	return nil
}
func (noopExperience) NewContinue(ContinueOptions) Continue { return nil }
func (noopExperience) NewRowSelection(RowSelectionOptions) RowSelection {
	return nil
}
func (noopExperience) NewHomeSelection(HomeSelectionOptions) HomeSelection {
	return nil
}
func (noopExperience) NewScopedCollection(ScopedCollectionOptions) ScopedCollection {
	return nil
}
func (noopExperience) NewPlaylistSelection(PlaylistSelectionOptions) PlaylistSelection {
	return nil
}
func (noopExperience) NewPostPlaySelection(PostPlaySelectionOptions) PostPlaySelection {
	return nil
}
func (noopExperience) NewDiscoverySelection(DiscoverySelectionOptions) DiscoverySelection {
	return nil
}
func (noopExperience) NewTrackPreferenceSelector(TrackPreferenceSelectorOptions) TrackPreferenceSelector {
	return nil
}
func (noopExperience) SearchFor(SearchSources, Visibility, func(*User) bool) Search {
	return nil
}
func (noopExperience) StatisticsDefaults(d Dashboard, r ResourceStatistics, _ func() time.Time) (Dashboard, ResourceStatistics) {
	return d, r
}
func (noopExperience) MergeShareFilter(filter, _ Filter) (Filter, bool) {
	return filter, false
}
func (noopExperience) ArrangeHome(_ context.Context, _ Recommender, _ *User, _ HubContext, _ string, rows []Hub, _ []NeutralHomeRow) ([]int, error) {
	idx := make([]int, len(rows))
	for i := range rows {
		idx[i] = i
	}
	return idx, nil
}
func (noopExperience) DetailExtras(context.Context, ExtrasSource, *Title, string, map[int]bool) ([]ExtraClip, error) {
	return nil, nil
}
func (noopExperience) DiscoverySearch(*DiscoveryFeatures) func(context.Context, *User, string, int) ([]Title, bool) {
	return nil
}
func (noopExperience) FamiliarFrom(any) func(context.Context, *User, []RatingKey) map[RatingKey]int {
	return nil
}
func (noopExperience) ContinueFilter(_ State, personal func(context.Context, *User, []Title) []Title) func(context.Context, *User, []Title) []Title {
	return personal
}
func (noopExperience) SameDayUnavailable(context.Context, *Title, time.Time, func(context.Context, []Title) []Title, AvailabilitySource) bool {
	return false
}
func (noopExperience) SeasonNextEpisode([]Title, map[RatingKey]WatchStatus, time.Time, func(*Title) bool) *Title {
	return nil
}
func (noopExperience) ShowOnDeck([]Title, map[RatingKey]WatchStatus, func(*Title) bool) *Title {
	return nil
}
func (noopExperience) RequestDatabaseObservation(context.Context) (int64, time.Duration) {
	return 0, 0
}
func (noopExperience) PlaybackMarkerRanges(context.Context, MarkerRanges, RatingKey, MediaInfo) ([]MarkerRange, error) {
	return nil, nil
}
func (noopExperience) CatalogSource() Catalog         { return nil }
func (noopExperience) CollectionsSource() Collections { return nil }
func (noopExperience) StateSource() State             { return nil }
func (noopExperience) PlaylistsSource() Playlists     { return nil }
func (noopExperience) RecommenderSource() Recommender { return nil }
func (noopExperience) VibeSearchSource() VibeSearcher { return nil }
func (noopExperience) SearchSources() SearchSources   { return SearchSources{} }
func (noopExperience) FavoriteShowsForFunc() func(context.Context, *User, []RatingKey) (map[RatingKey]bool, error) {
	return nil
}
func (noopExperience) FilterAvailableFunc() func(context.Context, []Title) []Title {
	return nil
}
func (noopExperience) JudgedOnFactsFunc() func(context.Context) func(Title) bool {
	return nil
}
func (noopExperience) PrioritizeAvailableFunc() func(context.Context, []Title) []Title {
	return nil
}
func (noopExperience) EpisodeOrderSource() EpisodeOrder      { return nil }
func (noopExperience) DiscoveryFeatures() *DiscoveryFeatures { return nil }
func (noopExperience) DashboardSource() Dashboard            { return nil }
func (noopExperience) ResourcesSource() ResourceStatistics   { return nil }
func (noopExperience) LibraryTitles() (string, string)       { return "", "" }
func (noopExperience) HomeRevision(context.Context, *User) (HomeRevision, bool, error) {
	return HomeRevision{}, false, nil
}
func (noopExperience) NoProviderWait(ctx context.Context) context.Context { return ctx }
func (noopExperience) LibraryGUIDs() LibraryGUIDs                         { return nil }
func (noopExperience) LibraryMetadata() LibraryMetadata                   { return nil }
func (noopExperience) Markers(context.Context, RatingKey, MediaInfo) ([]MarkerRange, error) {
	return nil, nil
}

// audioLanguageTier ranks one audio stream for a wanted language. When the
// viewer wants a regional variant (fr-FR), a variant named in the track title
// (VFF, VFQ, "French (Canada)") decides the match through the extended
// BCP-47 rank, so the exact variant beats an untagged track, which beats
// another region. A generic want keeps the plain language tier, and the
// viewer's preferred language also matches one that only the title names.
func audioLanguageTier(want string, st core.StreamInfo, preferred bool) int {
	if tag, ok := langtag.ParseCompatible(want); !ok || tag.Region == "" {
		tier := langtag.MatchTier(want, st.Language)
		if preferred {
			for _, tag := range trackmatch.Describe(st).Languages {
				tier = max(tier, langtag.MatchTier(want, tag))
			}
		}
		return tier
	}
	tags := trackmatch.Describe(st).Languages
	if len(tags) == 0 {
		tags = []string{st.Language}
	}
	// A region is more specific than the bare code of the same language beside
	// it. Other languages on a mixed track keep their bare code.
	regional := map[string]bool{}
	for _, raw := range tags {
		if tag, ok := langtag.ParseCompatible(raw); ok && tag.Region != "" {
			regional[tag.Primary] = true
		}
	}
	best := 0
	for _, raw := range tags {
		if tag, ok := langtag.ParseCompatible(raw); ok && tag.Region == "" && regional[tag.Primary] {
			continue
		}
		best = max(best, langtag.MatchRank(want, raw))
	}
	return best
}
