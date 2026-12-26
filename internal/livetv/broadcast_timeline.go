package livetv

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// broadcastTimeline is one viewer's own numbering of a shared output. A viewer
// can be moved to another rendition, rejoin a restarted channel, or watch their
// rendition's encoder be replaced. Each run of media from one encoder is a
// span. Listed segments keep pointing at the run that made them, under its own
// init section, until they leave the viewer's window; the viewer's numbers only
// ever go up. Until the first change they equal the output's own.
//
// Its lock is taken before a segment index's and never while ss.mu is needed.
type broadcastTimeline struct {
	mu     sync.Mutex
	moves  sync.Mutex      // serializes reading the current output with following it
	spans  []*deliverySpan // oldest first
	opened int             // spans ever opened
	epoch  time.Time       // wall time of the session's media second zero
	cutoff time.Time       // media that ended before this no longer exists for the viewer
	closed bool
}

type deliverySpan struct {
	index      transcode.SegmentIndex
	generation uint64
	number     int   // 1 for the session's first span; its breaks and inits are numbered by it
	shift      int64 // viewer's segment number minus the output's
	first      int64 // output segment numbers it covers
	last       int64 // newest one seen
	final      bool  // nothing after last belongs to it
	// clock is added to the output's wall times. It is zero unless the output
	// restarted on a clock behind media the viewer already has.
	clock      time.Duration
	start, end time.Time // on the viewer's clock
	release    func()
}

// deliverySegment is a listed segment under the viewer's own number.
type deliverySegment struct {
	transcode.Segment
	span *deliverySpan
}

// deliverySpanLimit bounds the encoder runs one viewer can keep readable. A
// rewind window reaches further back than any other; nobody needs more.
const deliverySpanLimit = 12

// deliveryRetention keeps a finished run readable after its last segment left
// the playlist, for a player still fetching what an earlier playlist listed.
const deliveryRetention = 30 * time.Second

var deliveryEnd = time.Unix(1<<40, 0)

func (t *broadcastTimeline) openLocked(index transcode.SegmentIndex, first transcode.Segment, next int64, clock time.Duration) bool {
	release := func() {}
	if media, ok := index.(transcode.GenerationIndex); ok {
		if release, ok = media.Retain(); !ok {
			return false
		}
	}
	t.opened++
	t.spans = append(t.spans, &deliverySpan{index: index, generation: first.Generation, number: t.opened, shift: next - first.Seq, first: first.Seq, last: first.Seq, clock: clock, start: first.Start.Add(clock), end: first.Start.Add(first.Duration + clock), release: release})
	for len(t.spans) > deliverySpanLimit {
		t.dropLocked()
	}
	return true
}

func (t *broadcastTimeline) dropLocked() {
	t.spans[0].release()
	t.spans = t.spans[1:]
}

func (t *broadcastTimeline) currentLocked() *deliverySpan {
	if len(t.spans) == 0 {
		return nil
	}
	return t.spans[len(t.spans)-1]
}

// follow records what index has published since the last call. When index is
// not the one being followed, the viewer moves to it at its first segment that
// starts where the old media ends; until there is one they stay where they are.
//
// A viewer's first segment is never before from, and none that allowed refuses is
// ever listed: the next one that may be follows without a gap in their numbers.
func (t *broadcastTimeline) follow(index transcode.SegmentIndex, from int64, allowed func(transcode.Segment) bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || index == nil {
		return
	}
	span := t.currentLocked()
	if span != nil && span.index != index {
		t.followLocked(span, allowed) // take everything the old output finished
		span = t.currentLocked()
		segments := index.Window(span.end.Add(-time.Second), deliveryEnd)
		join, clock := -1, time.Duration(0)
		for i, segment := range segments {
			// Runs of one channel share its clock but not its cuts. Never repeat
			// media, allowing for sub-frame rounding.
			if !segment.Start.Before(span.end.Add(-5 * time.Millisecond)) {
				join = i
				break
			}
		}
		if join < 0 {
			// A restarted channel normally reaches the end of the old media within
			// its published lead. Only a clock that moved leaves it further behind.
			all := index.Window(time.Time{}, deliveryEnd)
			if len(all) < 3 || span.growing() || span.end.Sub(all[len(all)-1].Start) <= 4*all[len(all)-1].Duration {
				return
			}
			// Its media follows the old media on the viewer's clock, which never
			// goes back.
			segments, join = all, len(all)-1
			clock = span.end.Sub(all[join].Start)
		}
		span.final = true
		if !t.openLocked(index, segments[join], span.last+span.shift+1, clock) {
			span.final = false
			return
		}
		span = t.currentLocked()
	}
	if span == nil {
		segments := index.Window(time.Time{}, deliveryEnd)
		for len(segments) > 0 && segments[0].Seq < from {
			segments = segments[1:]
		}
		if len(segments) == 0 || !t.openLocked(index, segments[0], segments[0].Seq, 0) {
			return
		}
		span = t.currentLocked()
	}
	t.followLocked(span, allowed)
}

// growing reports that the span's encoder can still add to it.
func (d *deliverySpan) growing() bool {
	media, ok := d.index.(interface{ Live() bool })
	return ok && media.Live()
}

func (t *broadcastTimeline) followLocked(span *deliverySpan, allowed func(transcode.Segment) bool) {
	for _, segment := range span.index.Window(span.end.Add(-span.clock), deliveryEnd) {
		if segment.Seq <= span.last {
			continue
		}
		if allowed != nil && !allowed(segment) {
			continue
		}
		if segment.Generation != span.generation || segment.Seq != span.last+1 {
			next := span.last + span.shift + 1
			span.final = true
			if !t.openLocked(span.index, segment, next, span.clock) {
				span.final = false
				return
			}
			span = t.currentLocked()
			continue
		}
		span.last, span.end = segment.Seq, segment.Start.Add(segment.Duration+span.clock)
	}
}

func (t *broadcastTimeline) started() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.spans) > 0
}

// end is the end of the newest listed segment, and the number after it.
func (t *broadcastTimeline) end() (at time.Time, next int64, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	span := t.currentLocked()
	if span == nil {
		return time.Time{}, 0, false
	}
	return span.end, span.last + span.shift + 1, true
}

// window lists the segments overlapping [from, until), oldest first and
// numbered without a gap.
func (t *broadcastTimeline) window(from, until time.Time) []deliverySegment {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []deliverySegment
	for i := len(t.spans) - 1; i >= 0; i-- {
		span := t.spans[i]
		var part []deliverySegment
		start := from
		if !start.IsZero() {
			start = start.Add(-span.clock)
		}
		for _, segment := range span.index.Window(start, until.Add(-span.clock)) {
			if segment.Seq < span.first || segment.Seq > span.last {
				continue
			}
			segment.Seq += span.shift
			segment.Start = segment.Start.Add(span.clock)
			part = append(part, deliverySegment{Segment: segment, span: span})
		}
		if len(part) == 0 {
			if len(out) > 0 {
				break
			}
			continue
		}
		if len(out) > 0 && part[len(part)-1].Seq+1 != out[0].Seq {
			// The newer run has already lost its beginning.
			break
		}
		out = append(part, out...)
	}
	return out
}

// find resolves a viewer's segment number to the run that made it. Numbers
// outside this viewer's own runs do not exist for them.
func (t *broadcastTimeline) find(number int64) (*deliverySpan, transcode.Segment, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.spans) - 1; i >= 0; i-- {
		span := t.spans[i]
		seq := number - span.shift
		if seq < span.first || seq > span.last {
			continue
		}
		segments := span.index.Since(seq-1, 1)
		if len(segments) == 0 || segments[0].Seq != seq ||
			!segments[0].Start.Add(segments[0].Duration+span.clock).After(t.cutoff) {
			return nil, transcode.Segment{}, false
		}
		return span, segments[0], true
	}
	return nil, transcode.Segment{}, false
}

// keepFrom ends access to media that finished before the viewer's window did,
// less the time a player may still take to fetch what it was told about.
func (t *broadcastTimeline) keepFrom(start time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cutoff := start.Add(-deliveryRetention); cutoff.After(t.cutoff) {
		t.cutoff = cutoff
	}
	for len(t.spans) > 1 && !t.spans[0].end.After(t.cutoff) {
		t.dropLocked()
	}
}

func (t *broadcastTimeline) span(number int) *deliverySpan {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, span := range t.spans {
		if span.number == number {
			return span
		}
	}
	return nil
}

func (t *broadcastTimeline) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	for len(t.spans) > 0 {
		t.dropLocked()
	}
}

// mediaZero is the wall time of the span's media timestamp zero.
func (d *deliverySpan) mediaZero() (time.Time, bool) {
	if media, ok := d.index.(transcode.GenerationIndex); ok {
		if format, ok := media.Generation(d.generation); ok {
			return format.Start.Add(d.clock - format.MediaStart), true
		}
	}
	return time.Time{}, false
}

// origin fixes the session's media second zero at its first run.
func (t *broadcastTimeline) origin(fallback func() (time.Time, error)) (time.Time, error) {
	t.mu.Lock()
	epoch := t.epoch
	span := t.currentLocked()
	if len(t.spans) > 0 {
		span = t.spans[0]
	}
	t.mu.Unlock()
	if !epoch.IsZero() {
		return epoch, nil
	}
	if span != nil {
		if zero, ok := span.mediaZero(); ok {
			epoch = zero
		}
	}
	if epoch.IsZero() {
		at, err := fallback()
		if err != nil {
			return time.Time{}, err
		}
		epoch = at
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.epoch.IsZero() {
		t.epoch = epoch
	}
	return t.epoch, nil
}

// initName is the span's init section in this viewer's playlists.
func (d *deliverySpan) initName() string {
	if d.number == 1 {
		return transcode.InitSegmentName
	}
	return fmt.Sprintf("init-%d.mp4", d.number)
}

func deliveryInitNumber(name string) (int, bool) {
	name = path.Base(name)
	if name == transcode.InitSegmentName {
		return 1, true
	}
	version, named := strings.CutPrefix(name, "init-")
	version, mp4 := strings.CutSuffix(version, ".mp4")
	if !named || !mp4 {
		return 0, false
	}
	n, err := strconv.Atoi(version)
	return n, err == nil && n > 1 && strconv.Itoa(n) == version
}

func (d *deliverySpan) serveInit(w http.ResponseWriter, r *http.Request) {
	if media, ok := d.index.(transcode.GenerationIndex); ok {
		media.ServeGenerationInit(w, r, d.generation)
		return
	}
	d.index.ServeInit(w, r)
}

func (d *deliverySpan) tracks() ([]transcode.DASHTrack, bool, error) {
	if media, ok := d.index.(transcode.GenerationIndex); ok {
		tracks, err := media.GenerationTracks(d.generation)
		return tracks, true, err
	}
	if media, ok := d.index.(transcode.DASHSegmentIndex); ok {
		tracks, err := media.DASHTracks()
		return tracks, true, err
	}
	return nil, false, nil
}

func (d *deliverySpan) format() (codecs string, width, height, bandwidth int) {
	if media, ok := d.index.(transcode.GenerationIndex); ok {
		if f, ok := media.Generation(d.generation); ok {
			return f.Codecs, f.Width, f.Height, f.Bandwidth
		}
	}
	return d.index.Format()
}

// followOutput brings the viewer's timeline up to date with the output their
// lease reads now. index is what a caller already read; a request that raced a
// move must not take the viewer back.
func (s *Service) followOutput(ss *session, index transcode.SegmentIndex) {
	ss.delivery.moves.Lock()
	defer ss.delivery.moves.Unlock()
	ss.mu.Lock()
	lease := ss.broadcast
	ss.mu.Unlock()
	if lease != nil {
		if current, err := lease.output(); err == nil {
			index = current
		}
	}
	from, allowed := int64(0), (func(transcode.Segment) bool)(nil)
	if lease != nil && lease.broadcast.shared() {
		lease.mu.Lock()
		allowed = lease.allowanceLocked()
		lease.mu.Unlock()
	}
	if lease != nil && lease.broadcast.shared() && !ss.delivery.started() {
		first, ready, _, err := lease.firstAllowed()
		if !ready || err != nil {
			return // nothing within this viewer's limit yet
		}
		from = first
	}
	ss.delivery.follow(index, from, allowed)
	if end, _, ok := ss.delivery.end(); ok && lease != nil {
		ss.delivery.keepFrom(s.deliveryFloor(lease, end))
	}
}

// deliveryFloor is the earliest media a viewer may ask for: as far back as the
// output keeps. An explicit rewind reaches it even where the ordinary playlist
// lists only the live window. Lists and addresses share it.
func (s *Service) deliveryFloor(lease *broadcastLease, end time.Time) time.Time {
	return end.Add(-max(lease.broadcast.dvr, s.latencyPolicy().PlaylistWindow()))
}

// deliveryStart is where a viewer's window opens when it ends at end: the
// rewind the channel offers, or the live playlist.
func (s *Service) deliveryStart(lease *broadcastLease, end time.Time) time.Time {
	if rewind := s.broadcastTimeshift(lease); rewind > 0 {
		return end.Add(-rewind)
	}
	return s.broadcastWindowStart(lease, end)
}

// deliveredSegment finds the exact media behind a viewer's segment number and
// checks it against their current access and the programme's policy.
func (s *Service) deliveredSegment(ctx context.Context, ss *session, number int64) (*deliverySpan, int64, error) {
	if ss.delivery.started() {
		s.followOutput(ss, nil) // moves the window's start along with its end
	}
	span, segment, ok := ss.delivery.find(number)
	if !ok {
		index, err := s.broadcastSegments(ctx, ss)
		if err != nil {
			return nil, 0, err
		}
		s.followOutput(ss, index)
		if span, segment, ok = ss.delivery.find(number); !ok {
			return nil, 0, core.ErrNotFound
		}
	}
	if !s.broadcastSegmentAllowed(ctx, ss, segment) {
		return nil, 0, core.ErrUnauthorized
	}
	return span, segment.Seq, nil
}

// deliveredSpan finds the encoder run behind an init section.
func (s *Service) deliveredSpan(ctx context.Context, ss *session, number int) (*deliverySpan, error) {
	if span := ss.delivery.span(number); span != nil {
		return span, nil
	}
	if ss.delivery.started() {
		return nil, core.ErrNotFound
	}
	index, err := s.broadcastSegments(ctx, ss)
	if err != nil {
		return nil, err
	}
	s.followOutput(ss, index)
	if span := ss.delivery.span(number); span != nil {
		return span, nil
	}
	return nil, core.ErrNotFound
}

// deliveryWindow lists a viewer's segments after checking each one's policy.
func (s *Service) deliveryWindow(ctx context.Context, ss *session, from, until time.Time) ([]deliverySegment, error) {
	ss.mu.Lock()
	user := ss.user
	ss.mu.Unlock()
	ctx, err := s.broadcastPolicyContext(ctx, ss, &user)
	if err != nil {
		return nil, err
	}
	segments := ss.delivery.window(from, until)
	for i := len(segments) - 1; i >= 0; i-- {
		if s.broadcastSegmentAllowed(ctx, ss, segments[i].Segment) {
			continue
		}
		if segments[i].span != segments[len(segments)-1].span {
			// An ended run the viewer may no longer see does not take the
			// current one with it.
			return segments[i+1:], nil
		}
		return nil, core.ErrUnauthorized
	}
	return segments, nil
}
