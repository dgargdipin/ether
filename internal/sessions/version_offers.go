package sessions

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lru"
)

type versionOfferScope struct {
	protocol frontend.Protocol
	viewer   int64
	device   string
	handle   string
}

func (v *versionHandles) RememberVersionOffer(scope frontend.VersionScope, handle string, variant core.ReleaseVariant) {
	if scope.Viewer == nil || scope.Device.ID == "" || scope.Protocol != v.protocol || handle == "" {
		return
	}
	if core.IsExplicitVersionSlotSelector(variant.ID) && (variant.Release.ID == "" || variant.Release.ID == variant.ID) {
		// Cold menu slots carry no concrete release.
		variant.Release = core.Release{}
	} else if core.IsAutoVersionSelector(variant.Release.ID) || core.IsExplicitVersionSlotSelector(variant.Release.ID) {
		return
	}
	key := versionOfferScope{scope.Protocol, scope.Viewer.ID, scope.Device.ID, normalizeVersionHandle(handle)}
	// Only stream facts participate in track selection. Do not retain heavy
	// probe data such as keyframe tables for every rendered menu.
	info := variant.Info
	variant.Info = core.MediaInfo{Streams: slices.Clone(info.Streams), Estimated: info.Estimated, ExternalProbe: info.ExternalProbe}
	if variant.SourceEstimate != nil {
		estimate := variant.PlaybackFacts()
		variant.SourceEstimate = &core.MediaInfo{Streams: slices.Clone(estimate.Streams), Estimated: estimate.Estimated}
	}
	b := v.broker
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.versionOffersShown == nil {
		b.versionOffersShown = lru.New(lru.Options[versionOfferScope, core.ReleaseVariant]{MaxEntries: 4096})
	}
	if previous, ok := b.versionOffersShown.Get(key); ok && variant.ID == variant.Release.ID &&
		previous.Release.ID == variant.Release.ID && core.IsExplicitVersionSlotSelector(previous.ID) {
		variant.ID = previous.ID
	}
	b.versionOffersShown.Add(key, variant)
}

func (b *Broker) shownVersionOffer(protocol frontend.Protocol, viewer int64, device, handle string) core.ReleaseVariant {
	b.mu.Lock()
	defer b.mu.Unlock()
	if handle == "" || b.versionOffersShown == nil {
		return core.ReleaseVariant{}
	}
	offer, _ := b.versionOffersShown.Get(versionOfferScope{protocol, viewer, device, normalizeVersionHandle(handle)})
	return offer
}

func selectedOfferedAudio(intent *frontend.PlayIntent, offered core.MediaInfo) (*core.StreamInfo, int) {
	if !intent.AudioSet && intent.AudioOrdinal == nil {
		return nil, -1
	}
	index := intent.Options.AudioStream
	if !intent.AudioSet {
		index, _ = sourceTrackIndex(offered, "audio", *intent.AudioOrdinal)
	}
	for pos := range offered.Streams {
		stream := &offered.Streams[pos]
		if stream.Type == "audio" && stream.Index == index && stream.Language != "" {
			return stream, pos
		}
	}
	return nil, -1
}

func remapOfferedAudio(intent *frontend.PlayIntent, offered, opened core.MediaInfo) {
	if !intent.AudioSet && intent.AudioOrdinal == nil {
		return
	}
	stream, pos := selectedOfferedAudio(intent, offered)
	intent.AudioOrdinal = nil
	intent.AudioSet, intent.Options.AudioStream = false, -1
	if stream != nil {
		if match := frontend.ResolveAudio(stream, pos, opened); match >= 0 {
			intent.AudioSet, intent.Options.AudioStream = true, opened.Streams[match].Index
		}
	}
}

// listedVersionOffer fills a concrete handle from the title-scoped index
// when the original menu is no longer in memory.
func (b *Broker) listedVersionOffer(item core.RatingKey, release string, offer core.ReleaseVariant) core.ReleaseVariant {
	if offer.Release.ID == "" && b.deps.LookupVersionRelease != nil {
		if current, ok := b.deps.LookupVersionRelease(item, release); ok {
			offer.Release = current
		}
	}
	return offer
}

// exactVersionContext reuses the advertised release if it carries enough
// metadata to resolve. A display-only active row can use the local index.
func (b *Broker) exactVersionContext(ctx context.Context, item core.RatingKey, release string, offer core.ReleaseVariant) context.Context {
	candidate := offer.Release
	if b.deps.LookupVersionRelease != nil {
		if current, ok := b.deps.LookupVersionRelease(item, release); ok {
			candidate = current
		}
	}
	if candidate.ID == release && (candidate.Protocol != "" || candidate.NZBURL != "" || candidate.NZBRef != "" || candidate.GUID != "") {
		return core.WithExactReleaseChoice(ctx, candidate)
	}
	return ctx
}

// pickedSlotFor is the explicit version slot whose listed release a handle
// play opens as release, or "" when the menu did not list release under one.
func pickedSlotFor(release string, chosen *core.ReleaseVariant, offered core.ReleaseVariant) string {
	for _, v := range []*core.ReleaseVariant{chosen, &offered} {
		if v != nil && v.Release.ID == release && core.IsExplicitVersionSlotSelector(v.ID) && v.ID != core.VersionCopySelector {
			return v.ID
		}
	}
	return ""
}
