package speech

import (
	"cmp"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/subtext"
)

func cuesOnPlaybackClock(cues []subtext.Cue, ch wavChunk) []subtext.Cue {
	kept := cues[:0]
	for _, cue := range cues {
		if cue.Start < 0 || cue.Start >= ch.duration {
			continue
		}
		cue.End = min(cue.End, ch.duration)
		// WebVTT writes milliseconds, so shorter clipped cues may disappear.
		if cue.End.Truncate(time.Millisecond) <= cue.Start {
			continue
		}
		cue.Start += ch.offset
		cue.End += ch.offset
		kept = append(kept, cue)
	}
	// Order by start only. Captions may overlap or share a start.
	slices.SortStableFunc(kept, func(a, b subtext.Cue) int {
		return cmp.Compare(a.Start, b.Start)
	})
	return kept
}
