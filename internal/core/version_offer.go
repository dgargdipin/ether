package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

type versionOfferKey struct{}

// VersionOffer holds the displayed facts for a concrete release behind a slot.
type VersionOffer struct {
	Release       Release
	Info          MediaInfo
	Label         string
	AudioLanguage string
	ExactChoice   bool
	SameTier      bool
}

type versionOffer struct {
	selector string
	offer    VersionOffer
}

// ErrVersionLanguageMissing reports that a language slot has no matching release.
var ErrVersionLanguageMissing = fmt.Errorf("no release matches the version's audio language: %w", ErrVersionUnavailable)

// WithVersionOffer carries the concrete release shown for a logical slot.
// The resolver still checks current policy and availability before opening it.
func WithVersionOffer(ctx context.Context, selector string, release Release) context.Context {
	return WithPlaybackVersionOffer(ctx, selector, VersionOffer{Release: release})
}

func WithVersionVariantOffer(ctx context.Context, selector string, variant ReleaseVariant, audioLanguage string) context.Context {
	info := variant.PlaybackFacts()
	return WithPlaybackVersionOffer(ctx, selector, VersionOffer{
		Release: variant.Release, Label: variant.Label, AudioLanguage: audioLanguage,
		Info: MediaInfo{Streams: slices.Clone(info.Streams), Estimated: info.Estimated},
	})
}

func WithPlaybackVersionOffer(ctx context.Context, selector string, offer VersionOffer) context.Context {
	if offer.Info.ExternalProbe {
		offer.Info = MediaInfo{Estimated: true}
	}
	id := offer.Release.ID
	if id == "" || IsExplicitVersionSlotSelector(id) || IsAutoVersionSelector(id) ||
		(!IsExplicitVersionSlotSelector(selector) && !(offer.ExactChoice && selector == id)) {
		return ctx
	}
	return context.WithValue(ctx, versionOfferKey{}, versionOffer{selector: selector, offer: offer})
}

// WithExactReleaseChoice carries a validated concrete release from a viewer's
// release picker into exact playback without triggering a second search.
func WithExactReleaseChoice(ctx context.Context, release Release) context.Context {
	return WithPlaybackVersionOffer(ctx, release.ID, VersionOffer{Release: release, ExactChoice: true})
}

type pickedVersionSlotKey struct{}

type pickedVersionSlot struct {
	release, slot string
}

// WithPickedVersionSlot records that release is opened because the viewer
// picked the explicit version slot it was listed under. Jellyfin, Emby and
// Vela open such a pick as the exact release their menu showed; playback
// records the slot, as for a slot opened by its selector, so the pick stays
// behind its own entry instead of becoming Auto's.
func WithPickedVersionSlot(ctx context.Context, release, slot string) context.Context {
	if release == "" || IsAutoVersionSelector(release) || IsExplicitVersionSlotSelector(release) || !IsExplicitVersionSlotSelector(slot) || slot == VersionCopySelector {
		return ctx
	}
	return context.WithValue(ctx, pickedVersionSlotKey{}, pickedVersionSlot{release: release, slot: slot})
}

// PickedVersionSlot is the slot WithPickedVersionSlot recorded for release,
// or "".
func PickedVersionSlot(ctx context.Context, release string) string {
	if picked, ok := ctx.Value(pickedVersionSlotKey{}).(pickedVersionSlot); ok && release != "" && picked.release == release {
		return picked.slot
	}
	return ""
}

func PlaybackVersionOffer(ctx context.Context, selector string) Release {
	return PlaybackVersionOfferDetails(ctx, selector).Release
}

func PlaybackVersionOfferDetails(ctx context.Context, selector string) VersionOffer {
	offer, _ := ctx.Value(versionOfferKey{}).(versionOffer)
	if offer.selector == selector {
		return offer.offer
	}
	return VersionOffer{}
}

// VersionCopySelector is only valid with a scoped offer for a listed release.
const VersionCopySelector = VersionSelectorPrefix + "eyJrIjoiY29weSJ9"

// MoreVersionsSelector asks playback to discover a streaming copy on demand.
const MoreVersionsSelector = VersionSelectorPrefix + "eyJrIjoic3RyZWFtIn0"

// RetryVersionCopy opens another copy of a listed version after its particular
// release fails. Pending acquisition still owns the original attempt.
func RetryVersionCopy(ctx context.Context, variant ReleaseVariant, audio string, failure error, open func(context.Context, string) (*PlaySession, error)) (*PlaySession, error) {
	fallbackInfo := variant.PlaybackFacts()
	if IsAutoVersionSelector(variant.Release.ID) || IsExplicitVersionSlotSelector(variant.Release.ID) ||
		(variant.Release.Info.Height <= 0 && variant.Release.Name == "" && fallbackInfo.Video() == nil) ||
		failure == nil || ctx.Err() != nil ||
		errors.Is(failure, ErrPreparing) || errors.Is(failure, ErrPrepareSlow) || errors.Is(failure, ErrDownloadQueued) ||
		errors.Is(failure, ErrReleaseIdentity) {
		return nil, failure
	}
	var pinned *PinnedReleaseError
	if errors.As(failure, &pinned) {
		return nil, failure
	}
	if !errors.Is(failure, ErrVersionUnavailable) && !errors.Is(failure, ErrNotAvailable) &&
		!errors.Is(failure, ErrNotFound) && !errors.Is(failure, ErrSourceChanged) &&
		!errors.Is(failure, ErrNotCached) && !errors.Is(failure, ErrSourceUnavailable) &&
		!errors.Is(failure, ErrReleaseRejected) && !errors.Is(failure, ErrArticleMissing) &&
		!errors.Is(failure, ErrArchiveUnstreamable) {
		return nil, failure
	}
	selector := variant.ID
	if !IsExplicitVersionSlotSelector(selector) {
		selector = VersionCopySelector
	}
	if audio == "" {
		audio = VersionSlotLanguage(selector)
	}
	offer := VersionOffer{Release: variant.Release, Info: fallbackInfo, Label: variant.Label, AudioLanguage: audio, SameTier: true}
	ps, err := open(WithPlaybackVersionOffer(ctx, selector, offer), selector)
	if err == nil && ps != nil && ps.Resolution != nil && ps.Resolution.VersionSelector == selector &&
		!IsAutoVersionSelector(ps.Resolution.Release.ID) && !IsExplicitVersionSlotSelector(ps.Resolution.Release.ID) &&
		ps.Resolution.Release.ID != variant.Release.ID {
		return ps, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, ErrPreparing) || errors.Is(err, ErrPrepareSlow) || errors.Is(err, ErrDownloadQueued) {
		return nil, err
	}
	return nil, failure
}

// PickedVersionError carries the displayed name and the source failure.
type PickedVersionError struct {
	Label    string
	Uncached bool
	// Cause is used in playback diagnostics. The viewer can still pick
	// another version using the existing version-unavailable response.
	Cause error
}

func (e *PickedVersionError) Error() string {
	message := "This version isn't available right now. Pick another version."
	if e.Uncached {
		message = "Your download services don't have a ready copy of this version. Pick another version."
	}
	if e.Label == "" {
		return message
	}
	return fmt.Sprintf("%s (%s)", message, e.Label)
}

func (e *PickedVersionError) Unwrap() error { return ErrVersionUnavailable }

func (o VersionOffer) Unavailable() *PickedVersionError {
	label := o.Label
	if label == "" && o.Release.Info.Height > 0 {
		label = ResolutionLabel(0, o.Release.Info.Height)
	}
	return &PickedVersionError{Label: label}
}

// ExactVersionRelease returns the concrete release a non-Auto selection names.
// A logical slot must have an offered release before it can be played exactly.
func ExactVersionRelease(selector string, offered ReleaseVariant) string {
	if IsExplicitVersionSlotSelector(selector) {
		selector = offered.Release.ID
	}
	if IsAutoVersionSelector(selector) || IsExplicitVersionSlotSelector(selector) {
		return ""
	}
	return selector
}
