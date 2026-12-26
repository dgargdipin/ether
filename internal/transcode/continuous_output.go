package transcode

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The tee is always drained. Slow readers lose only their own attachment.
type continuousFanout struct {
	mu      sync.Mutex
	readers map[chan []byte]struct{}
	closed  bool
}

func newContinuousFanout() *continuousFanout {
	return &continuousFanout{readers: make(map[chan []byte]struct{})}
}
func (f *continuousFanout) Write(b []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.readers) == 0 {
		return len(b), nil
	}
	p := append([]byte(nil), b...)
	for ch := range f.readers {
		select {
		case ch <- p:
		default:
			close(ch)
			delete(f.readers, ch)
		}
	}
	return len(b), nil
}
func (f *continuousFanout) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	for ch := range f.readers {
		close(ch)
		delete(f.readers, ch)
	}
}

type continuousTSReader struct {
	ctx     context.Context
	fan     *continuousFanout
	ch      chan []byte
	done    chan struct{}
	once    sync.Once
	pending []byte
	cancel  context.CancelFunc
}

func (r *continuousTSReader) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for len(r.pending) == 0 {
		select {
		case <-r.done:
			return 0, io.ErrClosedPipe
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		case p, ok := <-r.ch:
			if !ok {
				return 0, io.EOF
			}
			r.pending = p
		}
	}
	n := copy(b, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
func (r *continuousTSReader) Close() error {
	r.once.Do(func() {
		r.fan.mu.Lock()
		delete(r.fan.readers, r.ch)
		r.fan.mu.Unlock()
		close(r.done)
		if r.cancel != nil {
			r.cancel()
		}
	})
	return nil
}

type continuousSegmentIndex struct {
	published                []publishedSegment // the newest publishedWindow of media
	kicks                    chan struct{}
	lastReceived             time.Time
	lag                      time.Duration // publication lag of the newest segment
	maxLag                   time.Duration // worst lag since the last progress report
	peakLag                  time.Duration // worst lag within the last minute
	peakAt                   time.Time
	lagWarned                time.Time
	policySeq                int64
	policyTags               map[int64][]any
	enc                      *continuousEncoder
	mu                       sync.Mutex
	generations              []continuousGeneration // oldest first; one per encoder run with listed media
	segments                 []Segment
	startSeq                 int64
	next                     int64
	start                    time.Time
	duration                 time.Duration
	changed                  chan struct{}
	initRaw                  []byte
	codecs                   string
	width, height, bandwidth int
}

var _ SegmentIndex = (*continuousSegmentIndex)(nil)

// publishedWindow is how much finished media PublishedKbps averages over.
const publishedWindow = 30 * time.Second

type publishedSegment struct {
	bytes    int
	duration time.Duration
}

func (s *continuousSegmentIndex) notePublishedLocked(bytes int, duration time.Duration) {
	if bytes <= 0 || duration <= 0 {
		return
	}
	s.published = append(s.published, publishedSegment{bytes, duration})
	total := time.Duration(0)
	for i := len(s.published) - 1; i >= 0; i-- {
		if total += s.published[i].duration; total >= publishedWindow {
			s.published = append(s.published[:0], s.published[i:]...)
			return
		}
	}
}

// PublishedKbps is the bitrate of recently finished MPEG-TS media, sound and
// container included, or 0 before two segments are finished.
func (s *continuousSegmentIndex) PublishedKbps() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.published) < 2 {
		return 0
	}
	bytes, duration := 0, time.Duration(0)
	for _, segment := range s.published {
		bytes += segment.bytes
		duration += segment.duration
	}
	return int(float64(bytes) * 8 / duration.Seconds() / 1000)
}

func newContinuousSegmentIndex(e *continuousEncoder) *continuousSegmentIndex {
	f := e.req.Source
	g := (4*f.FPSNum + f.FPSDen/2) / f.FPSDen
	w, h := outputSize(f.Width, f.Height, e.req.Decision.MaxHeight)
	d := e.req.Decision
	if d.VideoCodec == "" {
		d.VideoCodec = "h264"
	}
	bandwidth := d.BitrateKbps
	if bandwidth <= 0 {
		bandwidth = videoBitrate(core.MediaInfo{}, d) + max(d.AudioBitrateKbps, 128)
	}
	startSeq := max(e.req.StartSeq, 0)
	return &continuousSegmentIndex{generations: []continuousGeneration{newContinuousGeneration(startSeq)}, enc: e, startSeq: startSeq, next: startSeq, policySeq: startSeq, duration: time.Second * time.Duration(g*f.FPSDen) / time.Duration(f.FPSNum), changed: make(chan struct{}), kicks: make(chan struct{}, 1), width: w, height: h, bandwidth: bandwidth * 1000}
}

// kick refreshes the index as soon as the store receives a file.
func (s *continuousSegmentIndex) kick() {
	select {
	case s.kicks <- struct{}{}:
	default:
	}
}
func (s *continuousSegmentIndex) setStart(at time.Time) { s.mu.Lock(); s.start = at; s.mu.Unlock() }
func (s *continuousSegmentIndex) nextSeq() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next
}
func (s *continuousSegmentIndex) setBandwidth(bps int) {
	if bps <= 0 {
		return
	}
	s.mu.Lock()
	s.bandwidth = bps
	s.mu.Unlock()
}
func (s *continuousSegmentIndex) ts(seq int64) string {
	return fmt.Sprintf("seg-%09d.ts", seq)
}
func (s *continuousSegmentIndex) mp4(seq int64) string {
	return fmt.Sprintf("fragment-%09d.m4s", seq)
}
func (s *continuousSegmentIndex) watch() {
	timer := time.NewTicker(20 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-s.enc.ctx.Done():
			return
		case <-timer.C:
			s.refresh()
		case <-s.kicks:
			s.refresh()
		}
	}
}
func (s *continuousSegmentIndex) refresh() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.start.IsZero() {
		return
	}
	if b, ok := s.enc.store.read("init.mp4"); ok && !bytes.Equal(b, s.initRaw) {
		if tracks, e := parseInitTracks(b); e == nil {
			var codecs []string
			for _, t := range tracks {
				codecs = append(codecs, t.Codecs)
				if t.Handler == "vide" {
					s.width = t.Width
					s.height = t.Height
				}
			}
			s.codecs = strings.Join(codecs, ",")
			s.initRaw = bytes.Clone(b)
			s.noteInitLocked()
		}
	}
	// A machine suspend can outlast the live window. Recover the retained
	// prefix from the muxer playlist rather than waiting forever for an evicted file.
	if b, ok := s.enc.store.read("index.m3u8"); ok {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:") {
				first, e := strconv.ParseInt(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"), 10, 64)
				if e == nil && first > s.next {
					s.next = first
					for seq := range s.policyTags {
						if seq < first {
							delete(s.policyTags, seq)
						}
					}
					for _, seg := range s.segments {
						s.enc.store.remove(s.ts(seg.Seq))
						s.enc.store.remove(s.mp4(seg.Seq))
					}
					s.segments = nil
				}
				break
			}
		}
	}
	for {
		tsAt, ok := s.enc.store.has(s.ts(s.next))
		if !ok {
			break
		}
		mp4At, ok := s.enc.store.has(s.mp4(s.next))
		if !ok {
			break
		}
		generation, ready := s.publishingGenerationLocked()
		if !ready {
			break
		}
		// Only the muxers' shared finished prefix is visible, so a viewer can
		// change delivery format at any boundary.
		segment := s.segment(s.next)
		received := tsAt
		if mp4At.After(received) {
			received = mp4At
		}
		s.noteLagLocked(segment, received)
		segment.PolicyTags = s.policyTags[s.next]
		segment.Generation = generation
		delete(s.policyTags, s.next)
		segment.Bytes = s.enc.store.size(s.ts(s.next))
		s.segments = append(s.segments, segment)
		s.notePublishedLocked(segment.Bytes, segment.Duration)
		s.next++
		s.evictLocked()
		close(s.changed)
		s.changed = make(chan struct{})
	}
}
func (s *continuousSegmentIndex) liveCount() int {
	cut := s.enc.req.SegmentDuration
	if cut <= 0 {
		cut = s.duration
	}
	return max(6, continuousWindow(s.enc.req.DVRLiveWindow, cut))
}

// fetchGrace keeps a segment readable after it leaves the offered window, for a
// player still fetching from the last playlist that listed it.
const fetchGrace = 30 * time.Second

// memoryCount is how many segments the store keeps in memory. An output without
// rewind has no other copy, so it covers the live window, the grace after it and
// the shorter opening segments.
func (s *continuousSegmentIndex) memoryCount() int {
	cut := s.enc.req.SegmentDuration
	if cut <= 0 {
		cut = s.duration
	}
	grace := continuousWindow(fetchGrace, cut)
	if s.enc.req.DVRWindow > 0 {
		return max(grace, s.liveCount())
	}
	_, opening, _ := continuousLadder(s.enc.req.Source, cut, s.enc.req.LiveSource)
	return grace + s.liveCount() + len(opening) + 1
}

func (s *continuousSegmentIndex) evictLocked() {
	if len(s.segments) == 0 {
		return
	}
	latest := s.segments[len(s.segments)-1]
	liveCount, window := s.liveCount(), s.enc.req.DVRWindow
	if window > 0 {
		window += fetchGrace
	} else {
		// Opening segments are short: count time, not segments.
		cut := s.enc.req.SegmentDuration
		if cut <= 0 {
			cut = s.duration
		}
		window = time.Duration(liveCount)*cut + fetchGrace
	}
	for len(s.segments) > 1 {
		first := s.segments[0]
		evict := LiveDVREvict(len(s.segments), liveCount, first.Start.Add(first.Duration).Sub(s.start), latest.Start.Add(latest.Duration).Sub(s.start), window)
		if !evict && s.enc.store.dvr != nil && len(s.segments) > liveCount {
			evict = first.Seq < s.enc.store.dvr.Floor() || !s.enc.store.retained(s.ts(first.Seq)) || !s.enc.store.retained(s.mp4(first.Seq))
		}
		if !evict {
			break
		}
		s.segments = s.segments[1:]
		s.enc.store.remove(s.ts(first.Seq))
		s.enc.store.remove(s.mp4(first.Seq))
	}
	for len(s.generations) > 1 && s.generations[1].firstSeq <= s.segments[0].Seq {
		s.generations = s.generations[1:]
	}
}

func (s *continuousSegmentIndex) Latest() (Segment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictLocked()
	if len(s.segments) == 0 {
		return Segment{}, false
	}
	return s.segments[len(s.segments)-1], true
}
func (s *continuousSegmentIndex) Window(from, until time.Time) []Segment {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictLocked()
	var out []Segment
	for _, seg := range s.segments {
		if seg.Start.Before(until) && seg.Start.Add(seg.Duration).After(from) {
			out = append(out, seg)
		}
	}
	return out
}
func (s *continuousSegmentIndex) Since(seq int64, max int) []Segment {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictLocked()
	if max <= 0 {
		return nil
	}
	i := sort.Search(len(s.segments), func(i int) bool { return s.segments[i].Seq > seq })
	end := i + min(max, len(s.segments)-i)
	return append([]Segment(nil), s.segments[i:end]...)
}
func (s *continuousSegmentIndex) Wait(ctx context.Context, after int64) (Segment, error) {
	if after < -1 || after == math.MaxInt64 {
		return Segment{}, core.ErrNotFound
	}
	for {
		s.mu.Lock()
		s.evictLocked()
		if len(s.segments) > 0 {
			first := s.segments[0].Seq
			if after == -1 && first == s.startSeq {
				out := s.segments[0]
				s.mu.Unlock()
				return out, nil
			}
			if after+1 < first {
				s.mu.Unlock()
				return Segment{}, core.ErrNotFound
			}
			if after+1 < s.next {
				out := s.segments[after+1-first]
				s.mu.Unlock()
				return out, nil
			}
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return Segment{}, ctx.Err()
		case <-s.enc.ctx.Done():
			s.enc.mu.Lock()
			err := s.enc.fatalErr
			s.enc.mu.Unlock()
			if err != nil {
				return Segment{}, err
			}
			return Segment{}, io.EOF
		case <-changed:
		}
	}
}
func (s *continuousSegmentIndex) serve(w http.ResponseWriter, r *http.Request, seq int64, mp4 bool) {
	s.mu.Lock()
	s.evictLocked()
	known := len(s.segments) > 0 && seq >= s.segments[0].Seq && seq < s.next
	s.mu.Unlock()
	if !known {
		http.NotFound(w, r)
		return
	}
	name := s.ts(seq)
	if mp4 {
		name = s.mp4(seq)
	}
	s.serveFile(w, r, name, mp4)
}
func (s *continuousSegmentIndex) serveFile(w http.ResponseWriter, r *http.Request, name string, mp4 bool) {
	body, at, done, e := s.enc.store.open(name)
	if e != nil {
		http.NotFound(w, r)
		return
	}
	defer done()
	ctype := "video/mp2t"
	if mp4 {
		ctype = "video/mp4"
	}
	core.SetMediaPaced(w, false)
	w.Header().Set("Content-Type", ctype)
	armSegmentDeadline(w)
	http.ServeContent(w, r, name, at, body)
}

// Playable checks that the opening playlist still has backing media. The
// index may outlive the encoder's store during teardown or recovery.
func (s *continuousSegmentIndex) Playable(segments []Segment, fmp4, warm bool) bool {
	if s.enc.ctx.Err() != nil || len(segments) == 0 {
		return false
	}
	if warm {
		s.mu.Lock()
		lastPublished := s.lastReceived
		s.mu.Unlock()
		if time.Since(lastPublished) > 3*s.enc.req.SegmentDuration {
			return false
		}
	}
	store := s.enc.store
	if fmp4 && !s.hasInit(segments[0].Generation) {
		return false
	}
	for _, segment := range segments {
		name := s.ts(segment.Seq)
		if fmp4 {
			name = s.mp4(segment.Seq)
		}
		if segment.Duration <= 0 || !store.retained(name) {
			return false
		}
	}
	return true
}

func (s *continuousSegmentIndex) ServeTS(w http.ResponseWriter, r *http.Request, seq int64) {
	s.serve(w, r, seq, false)
}
func (s *continuousSegmentIndex) ServeFMP4(w http.ResponseWriter, r *http.Request, seq int64) {
	s.serve(w, r, seq, true)
}
func (s *continuousSegmentIndex) ServeInit(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	init, _ := s.newestInitLocked()
	s.mu.Unlock()
	serveContinuousInit(w, r, init, "video/mp4")
}

// Apple players stop a live item whose playlist gains no segment for 1.5
// target durations. Publication lag is how much later than its own duration
// after the previous one a segment became servable: the gap a client sees
// beyond the cadence. Steady playlists declare TARGETDURATION = ceil(segment)+1
// (3 s for 2 s segments), giving >= 1 segment of stale-playlist margin; warn
// once publication lag uses half that margin.
func (s *continuousSegmentIndex) noteLagLocked(seg Segment, received time.Time) {
	lag := time.Duration(0)
	if !s.lastReceived.IsZero() {
		lag = max(0, received.Sub(s.lastReceived)-seg.Duration)
	}
	s.lastReceived = received
	s.lag = lag
	s.maxLag = max(s.maxLag, lag)
	if lag >= s.peakLag || time.Since(s.peakAt) > time.Minute {
		s.peakLag, s.peakAt = lag, time.Now()
	}
	segment := s.enc.req.SegmentDuration
	if segment <= 0 {
		segment = 4 * time.Second
	}
	if margin := max(segment, time.Second); lag > margin/2 && time.Since(s.lagWarned) > time.Minute && s.enc.m != nil {
		s.lagWarned = time.Now()
		s.enc.m.log.Warn("continuous output published late", "session", s.enc.req.SessionID, "segment", seg.Seq, "late", lag, "schedLate", SchedulerLate(lag+time.Second), "clientMargin", margin, "droppedHistoryWrites", s.enc.store.droppedWrites())
	}
}

// RecentLag is the worst publication lag within about the last minute.
func (s *continuousSegmentIndex) RecentLag() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.peakAt) > time.Minute {
		return s.lag
	}
	return s.peakLag
}

// PublishLag reports the newest segment's publication lag and the worst
// since the previous call.
func (s *continuousSegmentIndex) PublishLag() (latest, worst time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	latest, worst = s.lag, s.maxLag
	s.maxLag = s.lag
	return latest, worst
}

func (s *continuousSegmentIndex) Format() (string, int, int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.codecs, s.width, s.height, s.bandwidth
}
func (s *continuousSegmentIndex) AttachTS(ctx context.Context) (io.ReadCloser, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	f := s.enc.stream
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, io.EOF
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &continuousTSReader{cancel: cancel, ctx: ctx, fan: f, ch: make(chan []byte, 32), done: make(chan struct{})}
	f.readers[r.ch] = struct{}{}
	context.AfterFunc(ctx, func() { r.Close() })
	return r, nil
}

func continuousWindow(window, duration time.Duration) int {
	if window == 0 {
		return 6
	}
	return max(1, int((window+duration-1)/duration))
}

// recordPolicy follows the clock of the media being encoded, including short
// startup GOPs: tick counts the pictures the segments are really made of.
// Tags are accumulated before media can publish and released with DVR eviction.
func (s *continuousSegmentIndex) recordPolicy(tick int64, tags []any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	baseStart, _ := continuousSegmentFrames(s.enc.req.Source, s.enc.req.SegmentDuration, s.enc.req.LiveSource, s.startSeq)
	start, frames := continuousSegmentFrames(s.enc.req.Source, s.enc.req.SegmentDuration, s.enc.req.LiveSource, s.policySeq)
	for tick >= (start-baseStart)+frames {
		s.policySeq++
		start, frames = continuousSegmentFrames(s.enc.req.Source, s.enc.req.SegmentDuration, s.enc.req.LiveSource, s.policySeq)
	}
	if s.policyTags == nil {
		s.policyTags = make(map[int64][]any)
	}
	for _, tag := range tags {
		found := false
		for _, old := range s.policyTags[s.policySeq] {
			if old == tag {
				found = true
				break
			}
		}
		if !found {
			s.policyTags[s.policySeq] = append(s.policyTags[s.policySeq], tag)
		}
	}
}
