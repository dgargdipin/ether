package resolver

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// displayFactsFromRelease builds picker display hints from the tokens
// parsed out of the release name at search time. Nil when the name carries
// no usable tokens — a cold slot must stay blank, not synthetic.
func displayFactsFromRelease(r core.Release) *core.VersionDisplayFacts {
	info := r.Info
	facts := &core.VersionDisplayFacts{
		Height:       info.Height,
		VideoCodec:   info.VideoCodec,
		AudioCodec:   info.AudioCodec,
		HDR10:        info.HDR10,
		DolbyVision:  info.DolbyVision,
		Container:    info.Container,
		Source:       string(info.Source),
		Channels:     info.Channels,
		Atmos:        info.Atmos,
		Group:        info.Group,
		DynamicRange: displayDynamicRange(r.Name, info),
		IsPack:       info.FullSeason,
	}
	if facts.VideoCodec == "" && facts.Height == 0 && !facts.HDR10 && !facts.DolbyVision &&
		facts.AudioCodec == "" && facts.Source == "" && facts.Channels == "" &&
		!facts.Atmos && facts.Group == "" && facts.DynamicRange == "" && !facts.IsPack {
		return nil
	}
	if !info.FullSeason && len(info.Episodes) <= 1 && r.Size > 0 {
		facts.Size = r.Size
	} else if info.FullSeason && r.Size > 0 {
		facts.PackSize = r.Size
	}
	return facts
}

// DisplayFactsForRelease exports displayFactsFromRelease for projections
// that carry a concrete release without the resolver's variant pipeline.
func DisplayFactsForRelease(r core.Release) *core.VersionDisplayFacts {
	return displayFactsFromRelease(r)
}

// displayDynamicRange reads the explicit range token from a release name,
// boundary-aware so HDR10+ is not folded into HDR10 and a title word is not
// read as SDR. Display-only: ReleaseInfo.HDR10 keeps its broad meaning for
// ranking and eligibility. Precedence DV > HDR10+ > HDR10 > HLG > SDR.
func displayDynamicRange(name string, info core.ReleaseInfo) string {
	tokens := nameTokens(name)
	has := func(tok string) bool { return tokens[tok] }
	switch {
	case info.DolbyVision || has("DV") || has("DOVI") || has("DOLBYVISION") || has("DOLBY") && has("VISION"):
		return "DV"
	case has("HDR10+") || has("HDR10PLUS"):
		return "HDR10+"
	case has("HDR10"):
		return "HDR10"
	case has("HLG"):
		return "HLG"
	case has("SDR"):
		return "SDR"
	}
	return ""
}

func nameTokens(name string) map[string]bool {
	out := map[string]bool{}
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			out[b.String()] = true
			b.Reset()
		}
	}
	for _, r := range strings.ToUpper(name) {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '+' {
			b.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}
