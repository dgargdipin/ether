package core

import (
	"context"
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
}

type versionOffer struct {
	selector string
	offer    VersionOffer
}

// WithVersionOffer carries the concrete release shown for a logical slot.
// The resolver still checks current policy and availability before opening it.
func WithVersionOffer(ctx context.Context, selector string, release Release) context.Context {
	return WithPlaybackVersionOffer(ctx, selector, VersionOffer{Release: release})
}

func WithVersionVariantOffer(ctx context.Context, selector string, variant ReleaseVariant, audioLanguage string) context.Context {
	return WithPlaybackVersionOffer(ctx, selector, VersionOffer{
		Release: variant.Release, Label: variant.Label, AudioLanguage: audioLanguage,
		Info: MediaInfo{Streams: slices.Clone(variant.Info.Streams), Estimated: variant.Info.Estimated},
	})
}

func WithPlaybackVersionOffer(ctx context.Context, selector string, offer VersionOffer) context.Context {
	id := offer.Release.ID
	if !IsExplicitVersionSlotSelector(selector) || id == "" || IsExplicitVersionSlotSelector(id) || IsAutoVersionSelector(id) {
		return ctx
	}
	return context.WithValue(ctx, versionOfferKey{}, versionOffer{selector: selector, offer: offer})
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

// PickedVersionError carries the displayed name through shared playback errors.
type PickedVersionError struct {
	Label string
}

func (e *PickedVersionError) Error() string {
	const message = "This version isn't available right now. Pick another version."
	if e.Label == "" {
		return message
	}
	return fmt.Sprintf("%s (%s)", message, e.Label)
}

func (e *PickedVersionError) Unwrap() error { return ErrVersionUnavailable }

func (o VersionOffer) Unavailable() error {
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
