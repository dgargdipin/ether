package frontend

import (
	"context"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// VersionScope binds a version handle to an authenticated viewer, surface,
// device and host-built client capabilities. It grants no playback by itself.
type VersionScope struct {
	Viewer   *core.Viewer
	Device   core.Device
	Protocol Protocol
	Caps     core.ClientCaps
}

// MaxVersionHandleLength fits the longest version token, including a
// 512-byte selector, 17 bytes of claims, a 16-byte tag and the format prefix.
const MaxVersionHandleLength = 730

// VersionTarget is the authorized parent associated with an opaque handle.
// A caller must still open playback and revalidate the selected source.
type VersionTarget struct {
	Item core.RatingKey
	// Release is the candidate id named by the handle. Empty when the
	// handle was resolved by an older caller that only needed the parent.
	Release string
}

type VersionHandles interface {
	Issue(context.Context, VersionScope, core.RatingKey, string) (string, error)
	Resolve(context.Context, VersionScope, string) (VersionTarget, error)
	// MatchSession verifies that a scoped handle denotes the source bound to
	// this authenticated local playback session.
	MatchSession(context.Context, VersionScope, string, string) error
}

// VersionHandleRevoker retires an exact ID across viewers and nodes on the
// surface. It is for trusted host callers that have authorized retirement.
type VersionHandleRevoker interface {
	RevokeVersionHandle(context.Context, string) error
}

// StoredVersionLookup maps a handle without preparing a source. A compact
// handle may need the title's existing selector data. The caller must
// authorize the item before returning metadata.
type StoredVersionLookup interface {
	LookupStoredVersion(context.Context, VersionScope, string) (VersionTarget, error)
}

// ErrVersionNotStored means the lookup found no selector for this handle,
// so Resolve cannot map it either. It matches ErrNotFound with errors.Is.
var ErrVersionNotStored = fmt.Errorf("%w: version id not stored", core.ErrNotFound)

// StaleVersionResolver identifies a previously issued version handle on this
// surface whose release is no longer offered, while still verifying the viewer
// can access its parent item.
type StaleVersionResolver interface {
	ResolveStaleParent(context.Context, VersionScope, string) (core.RatingKey, error)
}

// Editions is an optional local-media catalogue and release variant resolver.
type Editions interface {
	Editions(context.Context, *core.Viewer, core.Device, core.RatingKey) ([]Version, error)
	Variants(ctx context.Context, req core.ResolveRequest, max int) ([]core.ReleaseVariant, error)
	RefillSearchCache(t *core.Title) <-chan struct{}
	Available(ctx context.Context, key core.RatingKey) (bool, bool)
}

// VersionDiscoveryPolicy identifies titles whose streaming options should be
// discovered only when the viewer chooses to play them.
type VersionDiscoveryPolicy interface {
	VersionDiscoveryOnPlay(context.Context, *Viewer, *Title) bool
}

// HubVersionPageBatch prepares version facts for a page of browse cards.
type HubVersionPageBatch interface {
	WithHubVersionPage(context.Context, *Viewer, []Title) context.Context
}

// HubReleaseSetPageBatch reads the stored sets used by lightweight hub menus.
type HubReleaseSetPageBatch interface {
	WithHubReleaseSetPage(context.Context, []Title) context.Context
}

// OnDeckReleasePageBatch prepares stored sets and vault copies for detailed
// menus on progress and queue pages.
type OnDeckReleasePageBatch interface {
	WithOnDeckReleasePage(context.Context, []Title) context.Context
}

// ReleaseMediaEstimator optionally supplies estimated media facts for a release.
type ReleaseMediaEstimator interface {
	EstimateReleaseMedia(*Title, Release, []string) MediaInfo
}

// EditionBatch resolves local copies for a page in one lookup.
type EditionBatch interface {
	EditionsMany(context.Context, *core.Viewer, core.Device, []core.RatingKey) (map[core.RatingKey][]Version, error)
}

// ProjectedVersionHandles issues handles from an authoritative server-side
// version projection. Playback still verifies authorization and eligibility.
type ProjectedVersionHandles interface {
	IssueProjectedVersions(context.Context, VersionScope, RatingKey, []string) (map[string]string, error)
}

// VersionHandleBatch is an optional bounded batch capability. It validates the
// whole requested offer set once and issues all handles atomically.
type VersionHandleBatch interface {
	IssueBatch(context.Context, VersionScope, core.RatingKey, []string) (map[string]string, error)
}

// AvailableVersionHandleBatch issues the authorized subset of a version menu.
type AvailableVersionHandleBatch interface {
	IssueAvailable(context.Context, VersionScope, core.RatingKey, []string) (map[string]string, error)
}

// AvailableVersionHandles issues the eligible subset of a version menu in
// one authorization pass. A selector absent from the current menu is omitted.
type AvailableVersionHandles interface {
	IssueAvailableVersions(context.Context, VersionScope, RatingKey, []string) (map[string]string, error)
}

// VersionOfferRecorder associates rendered release facts with the handles
// issued to this device, so admission can honour the source and track menu.
type VersionOfferRecorder interface {
	RememberVersionOffer(VersionScope, string, core.ReleaseVariant)
}

// VersionHandlePreview authorizes version names for item-scoped detail.
// Playback verifies a selected name through ListedVersionHandles.
type VersionHandlePreview interface {
	PreviewVersionHandles(context.Context, VersionScope, core.RatingKey, []string) (map[string]string, error)
}

// ReleaseChoiceSource lists and revalidates exact, viewer-picked releases.
type ReleaseChoiceSource interface {
	ReleaseChoices(context.Context, ResolveRequest, bool) ([]ReleaseVariant, error)
	CheckReleaseChoice(context.Context, ResolveRequest, Release, MediaInfo) error
	LookupReleaseChoice(context.Context, RatingKey, string) (Release, bool)
}

// VersionSlots is the cache-independent, configured version menu capability.
// labels permits cached release facts on detail responses; false is the cheap
// browse projection and must never search or resolve a title.
type VersionSlots interface {
	VersionSlots(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error)
}

// PublishedVersionSlots lists a related card's versions from what is
// already published: the title's release set as this process holds it.
// It never waits on a search or on reading a set it does not hold. ok is
// false when the set is not held yet: the card lists no versions, and the
// set is read behind the response so a later list has it.
type PublishedVersionSlots interface {
	PublishedVersionSlots(context.Context, core.ResolveRequest, int) (versions []core.ReleaseVariant, ok bool)
}

// StoredKindMedia supplies verified facts for an already-known local source.
// This lookup must never resolve the item or start a probe.
type StoredKindMedia interface {
	StoredKindMedia(context.Context, *Viewer, RatingKey) *MediaInfo
}

// StoredKindMediaPage supplies the same stored file facts for a page of cards.
type StoredKindMediaPage interface {
	StoredKindMediaPage(context.Context, *Viewer, []RatingKey) map[RatingKey]MediaInfo
}

// VersionSourceHealth exposes already-recorded source failures without probing.
type VersionSourceHealth interface {
	VersionSourceUnavailable(core.RatingKey, core.Release) bool
}

// VersionChoices inspects and clears a viewer's remembered version choice
// (stored beside owner pins in the resolver).
type VersionChoices interface {
	ViewerChoiceFor(context.Context, *core.Viewer, *core.Title) (*core.ViewerChoiceSummary, error)
	ClearViewerChoice(context.Context, *core.Viewer, *core.Title, string) (bool, error)
}

// VersionSwitcher swaps the underlying source of an active playback session to
// another offered version at the given position. When the target version needs
// a long fetch it leaves the active session undisturbed and returns ErrPreparing.
type VersionSwitcher interface {
	SwitchVersion(ctx context.Context, a SessionAccess, sessionID, versionHandle string, position time.Duration) (PlayPlan, error)
}

// ListedVersionHandles names configured version slots on list rows without
// a database write or an offer check per row. ResolveListed authorizes the
// named selector for the supplied parent at play time.
type ListedVersionHandles interface {
	ListedHandle(VersionScope, core.RatingKey, string) string
	ResolveListed(context.Context, VersionScope, core.RatingKey, string) (VersionTarget, error)
}

// ListedVersionPrefixResolver maps Infuse's abbreviated PlaybackInfo source ID
// only when exactly one current source for the authorized local item matches.
type ListedVersionPrefixResolver interface {
	ResolveListedPrefix(context.Context, VersionScope, core.RatingKey, string) (string, VersionTarget, error)
}

// OfflineVersionHandles validates the listed identity without following a
// live playback session's replacement release.
type OfflineVersionHandles interface {
	ResolveOfflineVersion(context.Context, VersionScope, core.RatingKey, string) (VersionTarget, error)
}

// VersionDeliveryChecker tests a version's cached facts against the surface's
// playback negotiation. False with no error means delivery is unverified.
type VersionDeliveryChecker interface {
	CheckVersionDelivery(PlanRequest, ReleaseVariant) (bool, *core.VersionIneligibleError)
}
