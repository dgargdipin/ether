package core

import "slices"

// CloneMediaInfo detaches every mutable fact while preserving nil and empty
// values. The caller must own the input or hold its writer's lock during this
// copy; cloning does not synchronize concurrent mutation of the input itself.
func CloneMediaInfo(info MediaInfo) MediaInfo {
	for _, field := range []**bool{&info.Has64bitOffsets, &info.OptimizedForStreaming} {
		if *field != nil {
			value := **field
			*field = &value
		}
	}
	if info.FormatStartTime != nil {
		value := *info.FormatStartTime
		info.FormatStartTime = &value
	}
	info.Streams = slices.Clone(info.Streams)
	info.Chapters = slices.Clone(info.Chapters)
	info.Keyframes = slices.Clone(info.Keyframes)
	if info.CopyTimeline != nil {
		p := *info.CopyTimeline
		info.CopyTimeline = &p
	}
	for i := range info.Streams {
		s := &info.Streams[i]
		for _, field := range []**bool{&s.DefaultDisposition, &s.ForcedDisposition, &s.HearingImpaired, &s.Original, &s.VisualImpaired, &s.Commentary, &s.Dub, &s.HDR10Plus, &s.DolbyVisionBLPresent, &s.DolbyVisionELPresent, &s.DolbyVisionRPUPresent, &s.ProbedInterlaced, &s.DolbyVisionConfigurationPresent, &s.DolbyVisionBLCompatibilityIDPresent} {
			if *field != nil {
				value := **field
				*field = &value
			}
		}
		for _, field := range []**int{&s.NALLengthSize, &s.ReferenceFrames, &s.VideoDelay, &s.BitsPerRawSample, &s.ProbedLevel, &s.ProbedDolbyVisionProfile, &s.ProbedDolbyVisionLevel} {
			if *field != nil {
				value := **field
				*field = &value
			}
		}
		for _, field := range []**int64{&s.AACConfigPTS, &s.AACSourceStart} {
			if *field != nil {
				value := **field
				*field = &value
			}
		}
		for _, field := range []**float64{&s.AverageFrameRate, &s.ReferenceFrameRate, &s.Rotation} {
			if *field != nil {
				value := **field
				*field = &value
			}
		}
	}
	return info
}
