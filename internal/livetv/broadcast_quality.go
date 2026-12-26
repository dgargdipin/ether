package livetv

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A library channel is sent in a few shared pictures, never one for each limit.
// Everyone who can shares the full picture; the rest share a smaller one that
// fits. Each running picture has one encoder, and keeps its size, frame rate and
// codec for as long as it runs.
//
// Only an encoder's bitrate changes, in place, under the one slot it holds. It is
// always the lowest of what the picture is for, what everyone watching allows and
// what the server keeps up with; see wantLocked, the only place that decides it.

// pictureStep is one picture at one bitrate. kbps includes sound.
type pictureStep struct {
	height, kbps int
	optional     bool // may be refused or taken back
	faster       bool // less work for a processor, at some quality
}

func (s pictureStep) same(o pictureStep) bool {
	return s.height == o.height && s.kbps == o.kbps && s.faster == o.faster
}

// allowed reports a picture within a viewer's limits.
func (s pictureStep) allowed(caps core.ClientCaps) bool {
	return (caps.MaxHeight <= 0 || s.height <= caps.MaxHeight) && (caps.MaxBitrateKbps <= 0 || s.kbps <= caps.MaxBitrateKbps)
}

// pictureLadder is every picture one channel can send.
type pictureLadder struct {
	full      pictureStep
	busy      pictureStep   // full while the server cannot keep up with it
	shareFrom int           // the lowest limit that shares full, lowered to it
	smaller   []pictureStep // for tighter limits, best first
}

const (
	smallestKbps            = 500
	lastShareKbps           = 3000 // full is lowered this far before a viewer is refused
	full1080FloorKbps       = 5000 // below it, 1080p from a processor looks worse than 720p at 3000 (VMAF)
	broadcastRenditionLimit = 3    // encoders one channel can run
)

func (p libraryPicture) ladder() pictureLadder {
	full := pictureStep{height: p.height, kbps: p.kbps, optional: p.upgraded}
	// Whoever shares the ordinary full picture shares a better one too, as long
	// as it looks at least as good at their limit.
	height, shareFrom := baselineFull(p.hardware)
	switch {
	case full.height > 1080:
		shareFrom = full.kbps // nobody else's limit lowers a 4K picture
	case full.height > height:
		shareFrom = max(shareFrom, full1080FloorKbps)
	}
	l := pictureLadder{full: full, shareFrom: min(shareFrom, full.kbps), busy: pictureStep{height: p.height, kbps: max(2000, p.kbps*5/8), faster: true}}
	if full.height > 1080 {
		l.smaller = append(l.smaller, pictureStep{height: 1080, kbps: 8000}, pictureStep{height: 1080, kbps: 6000})
	}
	for _, s := range []pictureStep{{height: 720, kbps: 5000}, {height: 720, kbps: 3000}, {height: 720, kbps: 2000}, {height: 480, kbps: 1000}} {
		if s.height <= full.height && s.kbps < full.kbps {
			l.smaller = append(l.smaller, s)
		}
	}
	return l
}

// step is the picture a viewer shares: the best that fits their limits.
func (l pictureLadder) step(caps core.ClientCaps) pictureStep {
	if (caps.MaxHeight <= 0 || l.full.height <= caps.MaxHeight) && (caps.MaxBitrateKbps <= 0 || caps.MaxBitrateKbps >= l.shareFrom) {
		return l.full
	}
	for _, s := range l.smaller {
		if s.allowed(caps) {
			return s
		}
	}
	least := pictureStep{height: 480, kbps: 1000}
	if caps.MaxBitrateKbps > 0 && caps.MaxBitrateKbps < least.kbps {
		least.kbps = min(smallestKbps, caps.MaxBitrateKbps)
	}
	return least
}

type retuner interface {
	Retune(to, from transcode.RetuneStep) <-chan transcode.RetuneResult
}

type channelReserver interface {
	ReserveChannelWork(transcode.ChannelWork) (*transcode.ChannelGrant, error)
}

func (b *broadcast) channelWork(step pictureStep) transcode.ChannelWork {
	kind := transcode.ChannelWorkBaseline
	if step.optional {
		kind = transcode.ChannelWorkOptional
	}
	return transcode.ChannelWork{Kind: kind, Codec: pictureCodec(step.height), Height: step.height, WorkingHeight: b.format.Height, FPSNum: b.format.FPSNum, FPSDen: b.format.FPSDen}
}

// stepChange is one requested bitrate. done closes once it applied or failed.
type stepChange struct {
	target pictureStep
	busy   bool // lowered for load
	done   chan struct{}
	err    error
}

func (b *broadcast) shared() bool { return b.ladder.full.kbps > 0 }

// pictureNow is the channel's picture: the one it started with, or 1080p once a
// 4K channel had to go to it.
func (b *broadcast) pictureNow() libraryPicture {
	if p := b.reduced.Load(); p != nil {
		return *p
	}
	return b.picture
}

func (b *broadcast) steps() pictureLadder {
	if p := b.reduced.Load(); p != nil {
		return p.ladder()
	}
	return b.ladder
}

// reduce ends a 4K channel's 4K encoder for good and leaves its slot to the
// 1080p one that replaces it. The channel runs on; viewers go over at one marked
// break in their playlist. startMu is held.
func (b *broadcast) reduce(limit core.ChannelPictureLimit, reason string) bool {
	b.mu.Lock()
	if b.closed || b.ctx.Err() != nil || b.picture.height <= 1080 || b.reduced.Load() != nil {
		b.mu.Unlock()
		return false
	}
	p := b.picture
	p.height, p.kbps, p.upgraded = 1080, steadyBitrateFloor(1080), false
	p.limit, p.reason = limit, reason
	b.reduced.Store(&p)
	var ended []*broadcastRendition
	var grants []*transcode.ChannelGrant
	for id, r := range b.renditions {
		if r.own.height <= 1080 {
			continue
		}
		b.noteRenditionSeqLocked(r)
		delete(b.renditions, id)
		ended = append(ended, r)
		if r.grant != nil {
			grants = append(grants, r.grant)
			r.grant = nil // its slot outlives the encoder
		}
		r.cancel()
	}
	b.lastViewer = time.Now()
	b.mu.Unlock()
	for _, r := range ended {
		_ = r.encoder.Close()
	}
	b.mu.Lock()
	if b.pictureGrant == nil && len(grants) > 0 && !b.closed && b.ctx.Err() == nil {
		b.pictureGrant, grants = grants[0], grants[1:]
	}
	b.mu.Unlock()
	for _, g := range grants {
		g.Release()
	}
	b.logger.Info("4K channel goes on at 1080p", "reason", reason)
	return true
}

// attachReduced lets in a viewer who cannot have 4K when no encoder is left: the
// channel goes to 1080p for everyone. refused is returned if that does not help.
func (b *broadcast) attachReduced(ctx context.Context, decision core.Decision, caps core.ClientCaps, refused error) (*broadcastRendition, error) {
	if caps.MaxHeight > 0 && caps.MaxHeight < 1080 || caps.MaxBitrateKbps > 0 && caps.MaxBitrateKbps < lastShareKbps || b.renditionID == nil {
		return nil, refused
	}
	b.startMu.Lock()
	defer b.startMu.Unlock()
	if b.reduced.Load() == nil {
		b.mu.Lock()
		uhd := false
		for _, r := range b.renditions {
			uhd = uhd || r.own.height > 1080 && r.audioEffects == decision.AppliedAudioEffects()
		}
		b.mu.Unlock()
		if !uhd || !b.reduce(core.ChannelPictureViewer, pictureUHDShared) {
			return nil, refused
		}
	} else if b.picture.height <= 1080 {
		return nil, refused
	}
	// Someone else may have done it since this viewer was refused.
	full := b.steps().full
	decision.MaxHeight, decision.BitrateKbps, decision.VideoCodec = full.height, full.kbps, pictureCodec(full.height)
	r, _, err := b.attachLocked(ctx, b.renditionID(full.height, full.kbps, decision.AppliedAudioEffects()), decision, caps)
	return r, err
}

// reducedStep is what a viewer who was to get 4K shares instead.
func (b *broadcast) reducedStep(decision core.Decision, caps core.ClientCaps) (string, core.Decision) {
	step := b.steps().step(caps)
	decision.MaxHeight, decision.BitrateKbps, decision.VideoCodec = step.height, step.kbps, pictureCodec(step.height)
	return b.renditionID(step.height, step.kbps, decision.AppliedAudioEffects()), decision
}

// continueReduced replaces a 4K encoder that stopped, without waiting for its
// viewers to ask: every second counts against what their players hold.
func (b *broadcast) continueReduced(decision core.Decision) {
	b.startMu.Lock()
	defer b.startMu.Unlock()
	if !b.reduce(core.ChannelPictureGraphics, pictureUHDStopped) || b.renditionID == nil {
		return
	}
	id, decision := b.reducedStep(decision, core.ClientCaps{})
	r, err := b.startRendition(b.ctx, id, decision, core.ClientCaps{})
	if err != nil {
		b.logger.Warn("1080p encoder did not start yet", "reason", err) // the next request tries again
		return
	}
	// Hold it until they have come over.
	time.AfterFunc(reducedHold, func() { b.releaseRendition(id, r, 0) })
}

const reducedHold = 10 * time.Second

// wantLocked is what r should encode, given everyone watching it.
func (b *broadcast) wantLocked(r *broadcastRendition, busy bool) pictureStep {
	want := r.own
	if busy && b.isFull(r) {
		want = b.steps().busy
	}
	want.faster = busy
	for limit := range r.limits {
		if limit < want.kbps {
			want.kbps = limit
			want.optional = want.optional && limit > b.steps().busy.kbps
		}
	}
	return want
}

// isFull reports the encoder of the channel's full picture.
func (b *broadcast) isFull(r *broadcastRendition) bool { return r.own.same(b.steps().full) }

// headingLocked is the step r's next segments will be made at.
func (r *broadcastRendition) headingLocked() (step pictureStep, busy bool) {
	if r.change != nil {
		return r.change.target, r.change.busy
	}
	return r.now, r.busy
}

// settleLocked asks r's encoder for the bitrate its viewers and load now want,
// from its next segment. It returns the change under way, or nil.
func (b *broadcast) settleLocked(r *broadcastRendition, busy bool) *stepChange {
	want := b.wantLocked(r, busy)
	if heading, was := r.headingLocked(); heading.same(want) && was == busy {
		return r.change
	}
	encoder, ok := r.encoder.(retuner)
	if !ok {
		return nil
	}
	if r.change == nil && r.now.same(want) {
		r.busy = busy // someone's limit already keeps it there
		return nil
	}
	step := func(s pictureStep) transcode.RetuneStep {
		return transcode.RetuneStep{BitrateKbps: s.kbps, Faster: s.faster, Work: b.channelWork(s)}
	}
	change := &stepChange{target: want, busy: busy, done: make(chan struct{})}
	r.change = change
	result := encoder.Retune(step(want), step(r.now))
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		out := <-result
		b.mu.Lock()
		if change.err = out.Err; out.Err == nil {
			r.now, r.busy, r.stepSeq, r.kbps = want, busy, out.Seq, want.kbps
			r.failures = 0
		} else if !errors.Is(out.Err, transcode.ErrRetuneSuperseded) {
			// It goes on as it was. Say so, and leave it alone for a while.
			r.failures++
			r.retryAt = time.Now().Add(min(pictureSettle<<min(r.failures-1, 4), 2*time.Minute))
		}
		if r.change == change {
			r.change = nil
		}
		b.updateExtraLocked()
		b.mu.Unlock()
		close(change.done)
		if !errors.Is(out.Err, transcode.ErrRetuneSuperseded) {
			b.logger.Info("channel bitrate changed", "rendition", r.id, "height", want.height, "bitrate_kbps", want.kbps, "busy", busy, "segment", out.Seq, "err", out.Err)
		}
	}()
	return change
}

// mateLocked is another running encoder of r's size that suits all its viewers.
// The full picture has none: nobody without a limit is moved below it.
func (b *broadcast) mateLocked(r *broadcastRendition) *broadcastRendition {
	if b.isFull(r) {
		return nil
	}
	for _, other := range b.renditions {
		if h, _ := other.headingLocked(); other != r && other.audioEffects == r.audioEffects && h.height == r.own.height && h.kbps <= b.wantLocked(r, r.busy).kbps {
			return other
		}
	}
	return nil
}

// updateExtraLocked offers playback the encoders whose viewers have a mate.
func (b *broadcast) updateExtraLocked() {
	if !b.shared() {
		return
	}
	for _, r := range b.renditions {
		if r.grant != nil {
			r.grant.SetExtra(b.mateLocked(r) != nil)
		}
	}
}

// placeLocked finds a running encoder for a viewer when no other can start: the
// closest within their limits, else a smaller picture lowered to them, else full.
func (b *broadcast) placeLocked(effects core.AudioEffects, caps core.ClientCaps) *broadcastRendition {
	var fits, lower, full *broadcastRendition
	for _, r := range b.renditions {
		if r.audioEffects != effects || caps.MaxHeight > 0 && r.own.height > caps.MaxHeight {
			continue
		}
		h, _ := r.headingLocked()
		if h.allowed(caps) {
			if fits == nil || better(h, fits) {
				fits = r
			}
		} else if b.isFull(r) {
			// A 4K picture is never lowered to someone's limit; see attachReduced.
			if caps.MaxBitrateKbps >= lastShareKbps && r.own.height <= 1080 {
				full = r
			}
		} else if lower == nil || !better(h, lower) {
			lower = r
		}
	}
	return cmp.Or(fits, lower, full)
}

func better(s pictureStep, than *broadcastRendition) bool {
	h, _ := than.headingLocked()
	return s.height > h.height || s.height == h.height && s.kbps > h.kbps
}

// spareLocked is the encoder that can end with the least loss to its viewers,
// because another of the same size takes them.
func (b *broadcast) spareLocked() *broadcastRendition {
	var spare *broadcastRendition
	loss := 0
	for _, r := range b.renditions {
		if mate := b.mateLocked(r); mate != nil {
			if d := r.now.kbps - mate.now.kbps; spare == nil || d < loss {
				spare, loss = r, d
			}
		}
	}
	return spare
}

// pictureSample is one second's evidence of whether an encoder keeps up.
type pictureSample struct {
	speed     float64 // ffmpeg's average since it started; 0 unknown
	repeating bool    // the output repeats pictures because this encoder is behind
	backlog   int     // ticks waiting for the encoder
	seq       int64   // newest finished segment
	lag       time.Duration
	segment   time.Duration
	fps       int
}

const (
	pictureSlowAfter  = 5 * time.Second
	pictureSettle     = 10 * time.Second
	pictureReturn     = time.Minute
	pictureReturnMax  = 10 * time.Minute
	pictureReturnFail = 2 * time.Minute // a step down this soon after a return makes it a failed one
)

// pictureHealth turns samples into step-down and return decisions.
type pictureHealth struct {
	slowSince, healthySince, settled, raised time.Time
	wait                                     time.Duration
	backlog, late                            int
	lateSeq                                  int64
}

func (h *pictureHealth) observe(now time.Time, s pictureSample) (down, up bool) {
	if h.wait == 0 {
		h.wait = pictureReturn
	}
	growing := s.backlog > h.backlog && s.backlog > s.fps/4
	h.backlog = s.backlog
	if s.seq != h.lateSeq {
		h.lateSeq = s.seq
		if s.segment > 0 && s.lag > s.segment/2 {
			h.late++
		} else {
			h.late = 0
		}
	}
	if now.Before(h.settled) {
		// The change itself holds up one segment.
		h.slowSince, h.late, h.healthySince = time.Time{}, 0, now
		return false, false
	}
	if s.repeating || s.speed > 0 && s.speed < 0.98 && growing {
		if h.slowSince.IsZero() {
			h.slowSince = now
		}
	} else {
		h.slowSince = time.Time{}
	}
	if !h.slowSince.IsZero() || h.late > 0 {
		h.healthySince = now
	}
	if h.healthySince.IsZero() {
		h.healthySince = now
	}
	if h.late >= 2 || !h.slowSince.IsZero() && now.Sub(h.slowSince) >= pictureSlowAfter {
		return true, false
	}
	return false, now.Sub(h.healthySince) >= h.wait
}

func (h *pictureHealth) lowered(now time.Time) {
	if !h.raised.IsZero() && now.Sub(h.raised) < pictureReturnFail {
		h.wait = min(2*max(h.wait, pictureReturn), pictureReturnMax)
	} else {
		h.wait = pictureReturn
	}
	h.raised = time.Time{}
	h.settle(now)
}

func (h *pictureHealth) returned(now time.Time) {
	h.raised = now
	h.settle(now)
}

// refused leaves the picture where it is and asks again after another wait.
func (h *pictureHealth) refused(now time.Time) { h.healthySince = now }

func (h *pictureHealth) settle(now time.Time) {
	h.settled, h.slowSince, h.late, h.healthySince = now.Add(pictureSettle), time.Time{}, 0, now
}

func (b *broadcast) samplePicture(r *broadcastRendition) pictureSample {
	s := pictureSample{segment: b.segment, fps: b.format.FPSNum / max(1, b.format.FPSDen)}
	s.repeating, s.backlog = r.queue.pressure()
	if source, ok := r.encoder.(interface{ RealtimeSpeed() float64 }); ok {
		s.speed = source.RealtimeSpeed()
	}
	if source, ok := r.encoder.Segments().(interface {
		NewestLag() (int64, time.Duration)
	}); ok {
		s.seq, s.lag = source.NewestLag()
	}
	return s
}

func (q *broadcastFrameQueue) pressure() (repeating bool, backlog int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.repeating, len(q.frames) - q.head
}

// watchPicture keeps one encoder at the bitrate it should have, for its lifetime.
func (b *broadcast) watchPicture(ctx context.Context, r *broadcastRendition) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		b.mu.Lock()
		grant := r.grant
		b.mu.Unlock()
		var yielded, conceded <-chan struct{}
		if grant != nil {
			yielded, conceded = grant.Yielded(), grant.Conceded()
		}
		yielding := false
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-conceded:
			b.mu.Lock()
			mate := b.mateLocked(r)
			if mate == nil {
				b.updateExtraLocked() // takes the offer back
			}
			b.mu.Unlock()
			if mate != nil {
				b.logger.Info("channel encoder ended for playback", "rendition", r.id, "viewers_to", mate.id)
				b.dropRendition(r.id, r)
				return
			}
			continue
		case <-yielded:
			yielding = true
		}
		change, was := b.stepPicture(time.Now(), r, b.samplePicture(r), yielding)
		if change == nil {
			if yielding {
				// Nothing to give up yet. Ask again in a second.
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-change.done:
		}
		b.mu.Lock()
		applied, busy := change.err == nil, change.busy
		b.mu.Unlock()
		switch now := time.Now(); {
		case !applied:
			r.health.refused(now)
		case busy && !was:
			r.health.lowered(now)
		case was && !busy:
			r.health.returned(now)
		default:
			r.health.settle(now)
		}
	}
}

// stepPicture applies one sample and reports the change it asked for, and whether
// r was lowered for load before it.
func (b *broadcast) stepPicture(now time.Time, r *broadcastRendition, sample pictureSample, yielding bool) (change *stepChange, was bool) {
	down, up := r.health.observe(now, sample)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.renditions[r.id] != r || r.change != nil || now.Before(r.retryAt) {
		return nil, r.busy
	}
	busy := r.busy
	switch {
	case down || yielding:
		busy = true
	case up:
		busy = false
	}
	want := b.wantLocked(r, busy)
	if want.kbps > r.now.kbps && !up && !r.health.steady(now) {
		return nil, r.busy
	}
	return b.settleLocked(r, busy), r.busy
}

// steady reports that nothing is wrong right now.
func (h *pictureHealth) steady(now time.Time) bool {
	return !now.Before(h.settled) && h.slowSince.IsZero() && h.late == 0
}
