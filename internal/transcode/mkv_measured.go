package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	androidMatroskaIndexWait       = 1500 * time.Millisecond
	androidMeasuredOpeningSegments = 3
	androidMeasuredOpeningCut      = 2 * time.Second
	androidMeasuredTarget          = 4 * time.Second
)

type matroskaCut struct {
	start, end time.Duration
}

func (s *Session) measuredMatroskaAwaitOpeningLocked() bool {
	if !s.measuredMKV || s.measuredMKVEOF || s.measuredMKVFull {
		return false
	}
	n := len(s.measuredMKVCuts)
	required := max(1, s.startupSegments)
	if s.androidMeasuredStartup() {
		required = 1
		if s.liveTarget > androidMeasuredTarget {
			// An unusually long opening cut indicates sparse keyframes. Measure
			// the rest of the opening before freezing its target.
			required = androidMeasuredOpeningSegments
		}
	}
	return n < required || (s.measuredMKVStartAt > 0 && s.measuredMKVCuts[n-1].end <= s.measuredMKVStartAt)
}

func (s *Session) androidMeasuredStartup() bool {
	return s.androidMatroskaHLS && s.base == 0 && s.measuredMKVStartAt == 0
}

func (s *Session) measuredMatroskaPlaylistLocked() []byte {
	if s.measuredMKVTarget == 0 && s.liveTarget > 0 {
		s.measuredMKVTarget = int64(s.liveTarget / time.Second)
	}
	var b bytes.Buffer
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", s.measuredMKVTarget)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	if s.measuredMKVFull && !s.measuredMKVPublished {
		b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	} else {
		b.WriteString("#EXT-X-PLAYLIST-TYPE:EVENT\n")
		s.measuredMKVPublished = true
	}
	b.WriteString("#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n")
	fmt.Fprintf(&b, "#EXT-X-MAP:URI=%q\n", initSegmentName(s.container))
	for n, cut := range s.measuredMKVCuts {
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s\n", (cut.end - cut.start).Seconds(), s.segName(n))
	}
	if s.measuredMKVEOF || s.measuredMKVFull {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.Bytes()
}

// Keep the published segment numbers and times when a late index supplies
// the rest of the map. The measured collector still validates each cut.
func (s *Session) promoteMatroskaPlaylistLocked(ctx context.Context) {
	if !s.measuredMKV || s.base != 0 ||
		s.measuredMKVFull || s.measuredMKVEOF || len(s.measuredMKVCuts) == 0 ||
		(s.cur != nil && !s.cur.finished && s.cur.measuredMKVPending) {
		return
	}
	input, ok := s.inputLease.(core.IndexedEncoderInput)
	if !ok || !s.decision.VideoCopy {
		return
	}
	points := landedInputKeyframes(ctx, input, s.input)
	if len(points) == 0 || s.info.Duration <= s.measuredMKVCuts[len(s.measuredMKVCuts)-1].end {
		return
	}
	prefix := s.measuredMKVCuts
	last := prefix[len(prefix)-1].end
	// A measured source clock can differ from the container's cue clock.
	// Keep measuring unless the last advertised boundary agrees with a Cue.
	aligned := false
	for _, point := range points {
		if point.Time >= last-matroskaCutTolerance && point.Time <= last+matroskaCutTolerance {
			aligned = true
			break
		}
	}
	if !aligned {
		return
	}
	var remaining []matroskaCut
	target := s.liveTarget
	if s.measuredMKVTarget == 0 {
		// The first playlist can advertise the target required by the
		// indexed cuts. A previously advertised target is immutable.
		target = s.info.Duration
	}
	var previous time.Duration
	for _, point := range points {
		if point.Time >= s.info.Duration-s.segDur/4 {
			break
		}
		if point.Time <= last+matroskaCutTolerance {
			continue
		}
		if !matroskaCutFits(point.Time-last, target) {
			if previous <= last || !matroskaCutFits(point.Time-previous, target) {
				return
			}
			remaining = append(remaining, matroskaCut{last, previous})
			last = previous
		}
		if point.Time >= last+s.segDur-matroskaCutTolerance {
			remaining = append(remaining, matroskaCut{last, point.Time})
			last = point.Time
		}
		previous = point.Time
	}
	if !matroskaCutFits(s.info.Duration-last, target) {
		if previous <= last || !matroskaCutFits(s.info.Duration-previous, target) {
			return
		}
		remaining = append(remaining, matroskaCut{last, previous})
		last = previous
	}
	remaining = append(remaining, matroskaCut{last, s.info.Duration})
	s.measuredMKVCuts = append(prefix, remaining...)
	if s.measuredMKVTarget == 0 {
		for _, cut := range remaining {
			target := time.Duration(math.Ceil((cut.end - cut.start).Seconds())) * time.Second
			s.liveTarget = max(s.liveTarget, target)
		}
	}
	s.measuredMKVFull = true
	s.total = len(s.measuredMKVCuts)
	s.log.Debug("promoted measured Matroska playlist", "prefix", len(prefix), "total", s.total)
}

func matroskaVideoStart(path string, track uint64) (time.Duration, error) {
	var at time.Duration
	var found bool
	err := mkvWalk(path, nil, func(f mkvFrame) bool {
		if f.track != track {
			return true
		}
		at, found = f.at, f.key
		return false
	})
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, errors.New("matroska: no opening video keyframe")
	}
	return at, nil
}

// The next chunk's first video PTS is the boundary. Open GOPs can
// present pictures out of decode order, so the muxer's EXTINF is only
// used for the final segment, where there is no next keyframe.
func (s *Session) collectMeasuredMatroska(r *run, exited, eof bool) {
	cr := r.chunks
	p, err := r.readPlaylist(filepath.Join(r.spec.Dir, r.spec.Playlist), exited)
	s.collectTextSubtitles(r)
	if err != nil || cr.next >= len(p.entries) {
		return
	}
	if !cr.mkvRead {
		cr.mkvVideo, cr.mkvNALLen, err = mkvVideoTrack(cr.initPath)
		if err != nil || cr.mkvVideo == 0 {
			s.failChunkRun(r, cr, "", errors.New("transcode: no Matroska video track in init"))
			return
		}
		cr.mkvRead = true
		s.heldMKV(r, cr)
	}
	for ; cr.next < len(p.entries); cr.next++ {
		entry := p.entries[cr.next]
		path := filepath.Join(cr.dir, entry.name)
		n, ok := ParseSegmentName(entry.name)
		if !ok {
			s.failChunkRun(r, cr, path, fmt.Errorf("transcode: invalid Matroska chunk name %q", entry.name))
			return
		}
		nextPath := filepath.Join(cr.dir, fmt.Sprintf("%05d.mkv", n+1))
		if !exited {
			// ssegment lists the chunk before it closes the file. Opening
			// the next chunk proves this one is safe to read and move.
			if _, err := os.Stat(nextPath); err != nil {
				return
			}
		}
		start, err := matroskaVideoStart(path, cr.mkvVideo)
		if err != nil {
			if !exited && cr.retryParseErr(s.m.now(), s.chunkParseRetryWindow()) {
				return
			}
			s.failChunkRun(r, cr, path, err)
			return
		}
		var end time.Duration
		switch {
		case cr.next+1 < len(p.entries) || !exited:
			// A readable keyframe in the open chunk is enough to measure
			// the boundary. A missing keyframe is only an error once
			// that file has closed, even if it is already in the list.
			closed := exited
			if !closed {
				_, statErr := os.Stat(filepath.Join(cr.dir, fmt.Sprintf("%05d.mkv", n+2)))
				closed = statErr == nil
			}
			end, err = matroskaVideoStart(nextPath, cr.mkvVideo)
			if err != nil && !closed {
				return
			}
		case eof:
			end = start + entry.dur
			if tail, ok, tailErr := mkvChunkEnd(path); tailErr == nil && ok {
				end = max(end, tail)
			}
			if end+time.Second < r.spec.Info.Duration {
				s.failChunkRun(r, cr, path, fmt.Errorf("transcode: Matroska ended at %s before source end %s", end, r.spec.Info.Duration))
				return
			}
		default:
			return
		}
		if err != nil {
			if !exited && cr.retryParseErr(s.m.now(), s.chunkParseRetryWindow()) {
				return
			}
			s.failChunkRun(r, cr, nextPath, err)
			return
		}
		cr.parseErrs = 0
		stop, err := s.addMeasuredMatroska(r, fmp4Chunk{path: path, start: start, end: end}, eof && cr.next+1 == len(p.entries))
		if err != nil {
			s.failChunkRun(r, cr, path, err)
			return
		}
		if stop {
			return
		}
	}
}

const matroskaCutTolerance = 2 * time.Millisecond

func matroskaCutFits(d, target time.Duration) bool {
	return math.Round(d.Seconds()*1e6) <= float64(target/time.Microsecond)
}

// measuredMatroskaCutDuration is shared by source warming and the collector.
func (s *Session) measuredMatroskaCutDuration(n int) time.Duration {
	segDur := s.segDur
	// Group fewer opening GOPs for Android. The collector still measures
	// each cut at the next real keyframe and keeps the normal steady cadence.
	if s.androidMatroskaHLS && s.base == 0 && s.measuredMKVStartAt == 0 && n < androidMeasuredOpeningSegments {
		segDur = min(segDur, androidMeasuredOpeningCut)
	}
	if n == 0 && s.measuredMKVOpening > 0 {
		segDur = s.measuredMKVOpening
	}
	return segDur
}

func (s *Session) addMeasuredMatroska(r *run, chunk fmp4Chunk, final bool) (bool, error) {
	cr := r.chunks
	s.mu.Lock()
	if s.closed || s.cur != r || r.stopped {
		s.mu.Unlock()
		return true, nil
	}
	n := r.next()
	// Promotion can supply a new boundary only before this cut starts.
	// Pending chunks may already span a candidate Cue.
	r.measuredMKVPending = true
	defer func() {
		s.mu.Lock()
		r.measuredMKVPending = len(cr.sl.pending) > 0
		s.mu.Unlock()
	}()
	start := s.segStart(n)
	segDur := s.measuredMatroskaCutDuration(n)
	first := r.produced == 0
	indexedTail := s.measuredMKVFull && n == s.total-1
	var boundary time.Duration
	if n < len(s.measuredMKVCuts) {
		boundary = s.measuredMKVCuts[n].end
	}
	target := time.Duration(s.measuredMKVTarget) * time.Second
	if target == 0 && s.androidMeasuredStartup() && s.liveTarget == androidMeasuredTarget {
		// A normal opening may be listed while this cut is being assembled.
		target = androidMeasuredTarget
	}
	s.mu.Unlock()

	if s.androidMeasuredStartup() && boundary == 0 && target > 0 && len(cr.sl.pending) > 0 &&
		!matroskaCutFits(chunk.end-cr.sl.pending[0].start, target) {
		// Close at the last real keyframe before adding a chunk that would
		// exceed the target. The new chunk opens the following segment.
		if stop, err := s.flushMeasuredMatroska(r, n); stop || err != nil {
			return stop, err
		}
		return s.addMeasuredMatroska(r, chunk, final)
	}

	if len(cr.sl.pending) == 0 {
		if n > 0 && chunk.end <= start+matroskaCutTolerance && chunk.start < start-matroskaCutTolerance {
			// A demuxer seek can deliver the previous GOP first.
			s.removals.remove(chunk.path)
			return false, nil
		}
		if n > 0 && (chunk.start < start-matroskaCutTolerance || chunk.start > start+matroskaCutTolerance) {
			return false, fmt.Errorf("transcode: Matroska segment %d starts at %s, expected %s", n, chunk.start, start)
		}
		if first && cr.heldOK && cr.heldSource != mkvSource(r) && runVideoCodec(r.spec) == "hevc" {
			if _, err := mkvSpliceHEVC(chunk.path, cr.mkvVideo, cr.mkvNALLen); err != nil {
				return false, fmt.Errorf("transcode: splice Matroska segment %d: %w", n, err)
			}
		}
		if n == 0 {
			start = chunk.start
		}
		cr.sl.pending = append(cr.sl.pending, chunk)
		cr.sl.pending[0].start = start
	} else {
		cr.sl.pending = append(cr.sl.pending, chunk)
		start = cr.sl.pending[0].start
	}
	if boundary == 0 {
		boundary = start + segDur
	}
	if !final && (indexedTail || chunk.end < boundary-matroskaCutTolerance) {
		return false, nil
	}
	return s.flushMeasuredMatroska(r, n)
}

func (s *Session) flushMeasuredMatroska(r *run, n int) (bool, error) {
	pending := r.chunks.sl.pending
	path := filepath.Join(r.chunks.dir, fmt.Sprintf("seg-%05d.mkv", n))
	if err := assembleChunks(path, ContainerMatroska, pending, s.removals.remove); err != nil {
		return false, err
	}
	r.chunks.sl.pending = nil
	return s.publishMeasuredMatroska(r, path, matroskaCut{pending[0].start, pending[len(pending)-1].end})
}

func (s *Session) publishMeasuredMatroska(r *run, path string, cut matroskaCut) (stop bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.cur != r || r.stopped {
		return true, nil
	}
	n := r.next()
	if n < len(s.measuredMKVCuts) {
		prev := s.measuredMKVCuts[n]
		if cut.start < prev.start-matroskaCutTolerance || cut.start > prev.start+matroskaCutTolerance ||
			(n+1 != s.total || !s.measuredMKVFull) &&
				(cut.end < prev.end-matroskaCutTolerance || cut.end > prev.end+matroskaCutTolerance) {
			return false, fmt.Errorf("transcode: Matroska segment %d differs from the published cut", n)
		}
	}
	if cut.end <= cut.start || n > len(s.measuredMKVCuts) ||
		(n == len(s.measuredMKVCuts) && (s.measuredMKVFull || s.measuredMKVEOF)) {
		return false, fmt.Errorf("transcode: invalid Matroska cut for segment %d", n)
	}
	if s.androidMeasuredStartup() && s.measuredMKVTarget == 0 {
		s.liveTarget = max(s.liveTarget, androidMeasuredTarget,
			time.Duration(math.Ceil((cut.end-cut.start).Seconds()))*time.Second)
	} else if s.liveTarget == 0 {
		target := 12 * time.Second
		s.liveTarget = time.Duration(math.Ceil(max(target, cut.end-cut.start).Seconds())) * time.Second
	}
	if s.androidMeasuredStartup() && n == len(s.measuredMKVCuts) && !matroskaCutFits(cut.end-cut.start, s.liveTarget) {
		return false, fmt.Errorf("transcode: Matroska cut is outside the playlist target: %w",
			&liveTargetError{segment: n, duration: cut.end - cut.start, target: s.liveTarget})
	}
	if err := s.validateLiveDurationLocked(n, cut.end-cut.start); err != nil {
		return false, fmt.Errorf("transcode: Matroska cut is outside the playlist target: %w", err)
	}
	if err := s.noteInitLocked(r, 0); err != nil {
		return false, err
	}
	dst := s.trackSegPath(0, n)
	if !s.done[0][n] {
		if err := os.Rename(path, dst); err != nil {
			return false, err
		}
		if s.mkvSources == nil {
			s.mkvSources = map[string]string{}
		}
		s.mkvSources[dst] = mkvSource(r)
		s.noteSegSizeLocked(n, dst)
		s.noteFirstFragmentLocked(r, 0, n, dst)
	} else {
		s.removals.remove(path)
	}
	if n == len(s.measuredMKVCuts) {
		s.measuredMKVCuts = append(s.measuredMKVCuts, cut)
	}
	s.done[0][n] = true
	s.preparationLocked("first-segment", 0)
	r.produced++
	r.maxDone = n
	// The assembled segment has committed and no chunks are pending.
	// Adopt here even if manifest reloads arrive during assembly.
	r.measuredMKVPending = false
	s.promoteMatroskaPlaylistLocked(context.Background())
	s.progressedLocked(r)
	return r.stopped, nil
}
