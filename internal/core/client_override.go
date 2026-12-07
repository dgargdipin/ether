package core

import "slices"

// ClientCapabilityOverride is an owner edit of one registry client.
// Nil slices and zero numbers leave the registry value in place.
// Device and registry device edits take precedence over runtime declarations.
// App defaults can also be made authoritative with Force.
type ClientCapabilityOverride struct {
	Force   bool   `json:"force,omitempty"`
	ID      string `json:"id,omitempty"`
	Product string `json:"product,omitempty"`
	// ProductExact marks a product-only override already scoped by the app editor
	// or migrated from the old substring matcher.
	ProductExact bool `json:"productExact,omitempty"`
	// ProductMatch preserves legacy substring selectors. New app edits are exact.
	ProductMatch string `json:"productMatch,omitempty"`
	// CopiedFrom identifies a migrated shared selector for the console badge.
	CopiedFrom string `json:"copiedFrom,omitempty"`
	Platform   string `json:"platform,omitempty"`
	Device     string `json:"device,omitempty"`
	// Version is the minimum client version (dotted numbers) this override requires.
	Version             string   `json:"version,omitempty"`
	VideoCodecs         []string `json:"videoCodecs,omitempty"`
	AudioCodecs         []string `json:"audioCodecs,omitempty"`
	Containers          []string `json:"containers,omitempty"`
	SubtitleCodecs      []string `json:"subtitleCodecs,omitempty"`
	DolbyVisionProfiles []int    `json:"dolbyVisionProfiles,omitzero"` // nil inherits; an empty list disables Dolby Vision
	MaxHeight           int      `json:"maxHeight,omitempty"`
	MaxBitrateKbps      int      `json:"maxBitrateKbps,omitempty"`
	HDR10               *bool    `json:"hdr10,omitempty"`
	DolbyVision         *bool    `json:"dolbyVision,omitempty"`
	// AlwaysEncodeVideo forces every transcoded or remuxed video stream for
	// matching clients onto the encoded path (keyframes on segment boundaries)
	// instead of stream-copying video. Direct play of the original file is
	// unaffected. Applies even when Force is false.
	AlwaysEncodeVideo bool   `json:"alwaysEncodeVideo,omitempty"`
	Notes             string `json:"notes,omitempty"`
}

// AddAudioCodecs unions owner additions with the decoder list in declaration order.
func AddAudioCodecs(codecs, additions []string) []string {
	if len(additions) == 0 {
		return codecs
	}
	out := slices.Clone(codecs)
	for _, codec := range additions {
		if canonicalAudioCodec(codec) == "" {
			continue
		}
		if !slices.ContainsFunc(out, func(existing string) bool {
			return canonicalAudioCodec(existing) == canonicalAudioCodec(codec)
		}) {
			out = append(out, canonicalAudioCodec(codec))
		}
	}
	return out
}

// OwnerPlaybackCaps identifies device facts that take precedence over the
// source's client profile. Streaming targets still govern converted output.
type OwnerPlaybackCaps struct {
	Audio                                                              []string
	Video, Containers, Subtitles, Height, Bitrate, HDR, DV, DVProfiles bool
}

func (o OwnerPlaybackCaps) Active() bool {
	return len(o.Audio) > 0 || o.Video || o.Containers || o.Subtitles || o.Height || o.Bitrate || o.HDR || o.DV || o.DVProfiles
}

func (o OwnerPlaybackCaps) SupportsAudio(codec string) bool {
	return (ClientCaps{AudioCodecs: o.Audio}).SupportsAudio(codec)
}
