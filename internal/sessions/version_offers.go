package sessions

import (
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
	if scope.Viewer == nil || scope.Device.ID == "" || scope.Protocol != v.protocol || handle == "" ||
		variant.Release.ID == "" || core.IsAutoVersionSelector(variant.Release.ID) || core.IsExplicitVersionSlotSelector(variant.Release.ID) {
		return
	}
	key := versionOfferScope{scope.Protocol, scope.Viewer.ID, scope.Device.ID, normalizeVersionHandle(handle)}
	// Only stream facts participate in track selection. Do not retain heavy
	// probe data such as keyframe tables for every rendered menu.
	variant.Info = core.MediaInfo{Streams: slices.Clone(variant.Info.Streams), Estimated: variant.Info.Estimated}
	b := v.broker
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.versionOffersShown == nil {
		b.versionOffersShown = lru.New(lru.Options[versionOfferScope, core.ReleaseVariant]{MaxEntries: 4096})
	}
	b.versionOffersShown.Add(key, variant)
}

func (b *Broker) shownVersionOffer(protocol frontend.Protocol, viewer int64, device, handle string) core.ReleaseVariant {
	b.mu.Lock()
	defer b.mu.Unlock()
	if handle == "" || b.versionOffersShown == nil {
		return core.ReleaseVariant{}
	}
	offer, _ := b.versionOffersShown.Get(versionOfferScope{protocol, viewer, device, handle})
	return offer
}

func offeredAudioLanguage(intent frontend.PlayIntent, info core.MediaInfo) string {
	index := intent.Options.AudioStream
	if !intent.AudioSet {
		if intent.AudioOrdinal == nil {
			return ""
		}
		var ok bool
		index, ok = sourceTrackIndex(info, "audio", *intent.AudioOrdinal)
		if !ok {
			return ""
		}
	}
	for _, stream := range info.Streams {
		if stream.Type == "audio" && stream.Index == index {
			return stream.Language
		}
	}
	return ""
}

func remapOfferedAudio(intent *frontend.PlayIntent, offered, opened core.MediaInfo) {
	if !intent.AudioSet && intent.AudioOrdinal == nil {
		return
	}
	index := intent.Options.AudioStream
	if !intent.AudioSet {
		index, _ = sourceTrackIndex(offered, "audio", *intent.AudioOrdinal)
	}
	intent.AudioOrdinal = nil
	intent.AudioSet, intent.Options.AudioStream = false, -1
	for pos, stream := range offered.Streams {
		if stream.Type != "audio" || stream.Index != index || stream.Language == "" {
			continue
		}
		if match := frontend.ResolveAudio(&stream, pos, opened); match >= 0 {
			intent.AudioSet, intent.Options.AudioStream = true, opened.Streams[match].Index
		}
		return
	}
}
