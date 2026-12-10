package resolver

import "github.com/braedonsaunders/ether/internal/core"

// displayFactsFromRelease builds picker display hints from the tokens
// parsed out of the release name at search time. Nil when the name carries
// no usable tokens — a cold slot must stay blank, not synthetic.
func displayFactsFromRelease(r core.Release) *core.VersionDisplayFacts {
	info := r.Info
	if info.VideoCodec == "" && info.Height == 0 && !info.HDR10 && !info.DolbyVision && info.AudioCodec == "" {
		return nil
	}
	facts := &core.VersionDisplayFacts{
		Height:      info.Height,
		VideoCodec:  info.VideoCodec,
		AudioCodec:  info.AudioCodec,
		HDR10:       info.HDR10,
		DolbyVision: info.DolbyVision,
		Container:   info.Container,
	}
	if !info.FullSeason && len(info.Episodes) <= 1 && r.Size > 0 {
		facts.Size = r.Size
	}
	return facts
}
