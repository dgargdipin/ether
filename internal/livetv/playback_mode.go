package livetv

import "context"

type PlaybackMode string

const (
	PlaybackAutomatic PlaybackMode = "automatic"
	PlaybackCopyFirst PlaybackMode = "copy-first"
)

func (mode PlaybackMode) valid() bool {
	return mode == "" || mode == PlaybackAutomatic || mode == PlaybackCopyFirst
}

func (s *Service) copyFirstAtTune(ctx context.Context, c Channel) bool {
	if c.Kind != "iptv" || c.Transcode || s.stabilityPreset(c) == stabilityRockSolid || (c.Look != nil && c.Look.LookID != "") {
		return false
	}
	if c.PlaybackMode != "" {
		return c.PlaybackMode == PlaybackCopyFirst
	}
	// Use the preferred configured input even if it is in cooldown. A backup
	// taking over must not change the playback policy of the channel.
	id := c.SourceID
	if normalizeStreamSources(&c) == nil {
		for _, input := range c.StreamSources {
			if input.Enabled {
				id = streamSourceOwner(c, input)
				break
			}
		}
	}
	entry, err := s.sourceEntry(ctx, id)
	return err == nil && entry.playbackMode == PlaybackCopyFirst
}
