package core

import "strings"

// HLSMasterRungs selects the variants a player can switch between. Legacy
// sessions (including remote encoders) expose the ladder metadata only.
// Their lower encodes inherit the base's audio and subtitle decisions.
func HLSMasterRungs(hs HLSSession) []HLSRung {
	if adaptive, ok := hs.(AdaptiveHLSSession); ok {
		if rungs := adaptive.AdaptiveRungs(); rungs != nil {
			return rungs
		}
	}
	ladder, ok := hs.(HLSLadderSession)
	if !ok {
		return nil
	}
	rungs := ladder.Rungs()
	if len(rungs) < 2 {
		return rungs
	}
	base := rungs[0]
	video, audio := hlsRungCodecParts(base)
	switchable := []HLSRung{base}
	for _, r := range rungs[1:] {
		rungVideo, rungAudio := hlsRungCodecParts(r)
		if video != "" && video == rungVideo && audio == rungAudio &&
			r.DynamicRange == base.DynamicRange && r.FrameRate == base.FrameRate &&
			r.Bandwidth > 0 && r.Bandwidth < base.Bandwidth {
			switchable = append(switchable, r)
		}
	}
	return switchable
}

func hlsRungCodecParts(r HLSRung) (video, audio string) {
	video, audio, _ = strings.Cut(r.Codecs, ",")
	video, _, _ = strings.Cut(video, ".")
	if r.Codec != "" {
		video = r.Codec
	}
	return video, audio
}

// OneEncodePerResolution selects the highest bitrate among eligible encodes
// for each picture size. Source copy retains its own variant.
func OneEncodePerResolution(rungs []HLSRung) []HLSRung {
	best := make(map[[2]int]int)
	for i, r := range rungs {
		if r.VideoCopy {
			continue
		}
		size := [2]int{r.Width, r.Height}
		if previous, ok := best[size]; !ok || r.Bandwidth > rungs[previous].Bandwidth {
			best[size] = i
		}
	}
	out := make([]HLSRung, 0, len(rungs))
	for i, r := range rungs {
		if r.VideoCopy || best[[2]int{r.Width, r.Height}] == i {
			out = append(out, r)
		}
	}
	return out
}
