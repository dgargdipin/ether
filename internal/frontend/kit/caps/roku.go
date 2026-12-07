package caps

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Jellyfin Roku seeds every HLS video profile with AC3 before it checks what
// the attached audio output can decode. On stereo setups without a Dolby
// decoder, the direct-play and codec profiles declare AAC and omit AC3.
// Use AAC for this contradictory HLS target so the player can open the audio.
func normalizeRokuStereoHLS(protocol core.Protocol, product string, profiles *core.ClientCapabilityProfiles) {
	if profiles == nil || protocol != "jellyfin" ||
		(!strings.EqualFold(product, "Jellyfin Roku") && !strings.EqualFold(product, "Jellyfin for Roku")) {
		return
	}
	aac, ac3 := false, false
	for _, profile := range profiles.DirectPlay {
		if profile.MediaType == "video" {
			aac = aac || slices.Contains(profile.AudioCodecs, "aac")
			ac3 = ac3 || slices.Contains(profile.AudioCodecs, "ac3")
		}
	}
	for _, profile := range profiles.Codecs {
		if profile.MediaType == "videoaudio" {
			aac = aac || slices.Contains(profile.Codecs, "aac")
			ac3 = ac3 || slices.Contains(profile.Codecs, "ac3")
		}
	}
	if !aac || ac3 {
		return
	}
	for i := range profiles.Transcoding {
		p := &profiles.Transcoding[i]
		if p.MediaType != "video" || p.Delivery != "hls" || p.MaxAudioChannels != "2" || !slices.Contains(p.AudioCodecs, "ac3") {
			continue
		}
		p.AudioCodecs = slices.DeleteFunc(p.AudioCodecs, func(codec string) bool { return codec == "ac3" })
		p.AudioCodecs = add(p.AudioCodecs, "aac")
	}
}
