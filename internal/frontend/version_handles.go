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

// VersionTarget is the authorized parent associated with an opaque handle.
// A caller must still open playback and revalidate the selected source.
type VersionTarget struct {
	Item core.RatingKey
	// Release is the candidate id stored with the handle. Empty when the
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

// StoredVersionLookup maps an issued handle without listing offers or preparing
// a source. The caller must authorize the item before returning metadata.
type StoredVersionLookup interface {
	LookupStoredVersion(context.Context, VersionScope, string) (VersionTarget, error)
}

// ErrVersionNotStored is a StoredVersionLookup result: the lookup read the
// handle's row and there is none, so Resolve (which reads the same row
// first) cannot map it either. It matches ErrNotFound with errors.Is.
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

// ReleaseMediaEstimator optionally supplies estimated media facts for a release.
type ReleaseMediaEstimator interface {
	EstimateReleaseMedia(*Title, Release, []string) MediaInfo
}

// EditionBatch resolves local copies for a page in one lookup.
type EditionBatch interface {
	EditionsMany(context.Context, *core.Viewer, core.Device, []core.RatingKey) (map[core.RatingKey][]Version, error)
}

// ProjectedVersionHandles stores handles from an authoritative server-side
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

// VersionOfferRecorder associates rendered release facts with the handles
// issued to this device, so admission can honour the source and track menu.
type VersionOfferRecorder interface {
	RememberVersionOffer(VersionScope, string, core.ReleaseVariant)
}

// VersionHandlePreview authorizes version names for item-scoped detail.
// Playback registers a selected name through ListedVersionHandles.
type VersionHandlePreview interface {
	PreviewVersionHandles(context.Context, VersionScope, core.RatingKey, []string) (map[string]string, error)
}

// ReleaseChoiceSource lists and revalidates exact, viewer-picked releases.
type ReleaseChoiceSource interface {
	ReleaseChoices(context.Context, ResolveRequest, bool) ([]ReleaseVariant, error)
	CheckReleaseChoice(context.Context, ResolveRequest, Release, MediaInfo) error
	LookupReleaseChoice(RatingKey, string) (Release, bool)
}

// VersionSlots is the cache-independent, configured version menu capability.
// labels permits cached release facts on detail responses; false is the cheap
// browse projection and must never search or resolve a title.
type VersionSlots interface {
	VersionSlots(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error)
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
// a database write or an offer check per row. ListedHandle derives the same
// id Issue would; ResolveListed authorizes one such id for its known parent
// at play time (the offer check Issue skipped) and records it so later
// lookups resolve it like any issued handle.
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
