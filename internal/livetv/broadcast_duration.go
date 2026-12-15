package livetv

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

const programmeEOFMargin = 3 * time.Second

type programmeTiming struct {
	duration     time.Duration
	estimated    bool
	offset       time.Duration // source position of the decoder's first frame
	sourceOffset time.Duration // source position at the scheduled start
}

type programmeTail struct {
	id, blockID string
	start, end  time.Time
}

func (t programmeTail) programme() Programme {
	return Programme{
		ID: t.id, BlockID: t.blockID, Start: t.start, End: t.end,
		Item: Item{Slate: "break", DurationMS: t.end.Sub(t.start).Milliseconds()},
	}
}

// Trim the active airing against the selected file. Keep the guide and
// following boundaries stable and cover the remainder with a break bumper.
func (p *scheduleBroadcastPlanner) noteProgrammeDuration(plan broadcastPlan, source programmeTiming, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if source.duration <= 0 || source.estimated {
		delete(p.shortAirings, plan.id)
		return
	}
	p.setProgrammeEnd(plan, maxTime(now, plan.start.Add(source.duration-source.sourceOffset)))
}

// Caller holds p.mu. The broadcast plan ID binds this tail to the media
// and interval it was calculated for.
func (p *scheduleBroadcastPlanner) setProgrammeEnd(plan broadcastPlan, end time.Time) {
	if !end.Before(plan.end) {
		delete(p.shortAirings, plan.id)
		return
	}
	if p.shortAirings == nil {
		p.shortAirings = make(map[string]programmeTail)
	}
	p.shortAirings[plan.id] = programmeTail{
		id: plan.id + "-source-end", blockID: plan.blockID, start: end, end: plan.end,
	}
}

func (p *scheduleBroadcastPlanner) tailPlan(id string) (broadcastPlan, bool) {
	tail, ok := p.shortAirings[id]
	if !ok {
		return broadcastPlan{}, false
	}
	fill := tail.programme()
	return broadcastPlan{
		id: tail.id, start: tail.start, end: tail.end,
		element: "break", interstitial: true, liveMoment: true,
		open: func(ctx context.Context) (transcode.Decoder, func(), error) {
			c := p.s.personalChannel(ctx, p.channel, &p.user)
			request := p.s.clipRequest(c, fill)
			if decoder, release, err := p.s.openGraphicsDecoder(ctx, p.runner, request, p.format, true); err == nil {
				return decoder, release, nil
			}
			request.Bind["screen.reason"] = "moment"
			return p.s.openSignalDecoder(ctx, request, p.format)
		},
	}, true
}

func (b *broadcast) finishedProgramme(plan broadcastPlan, input *broadcastInput, now time.Time) bool {
	p, ok := b.planner.(*scheduleBroadcastPlanner)
	if !ok || !plan.programme || plan.mediaKey == 0 || input.lastFrameAt.IsZero() {
		return false
	}
	source := input.source
	position := source.offset + b.format.FrameTime(input.decodedFrames)
	atSourceEnd := source.duration > 0 && position >= source.duration-programmeEOFMargin
	if !atSourceEnd && plan.end.After(now.Add(programmeEOFMargin)) {
		return false
	}
	p.mu.Lock()
	p.setProgrammeEnd(plan, now)
	p.mu.Unlock()
	b.logger.Debug("broadcast programme finished", "input", plan.id, "sourcePosition", position, "sourceDuration", source.duration, "slotEnd", plan.end)
	return true
}
