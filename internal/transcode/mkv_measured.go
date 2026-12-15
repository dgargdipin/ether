package transcode

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type matroskaCut struct {
	start, end time.Duration
}

func (s *Session) measuredMatroskaAwaitOpeningLocked() bool {
	if !s.measuredMKV || s.measuredMKVEOF {
		return false
	}
	n := len(s.measuredMKVCuts)
	return n < max(1, s.startupSegments) || (s.measuredMKVStartAt > 0 && s.measuredMKVCuts[n-1].end <= s.measuredMKVStartAt)
}

func (s *Session) measuredMatroskaPlaylistLocked() []byte {
	var b bytes.Buffer
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", int(s.liveTarget/time.Second))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:EVENT\n")
	b.WriteString("#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n")
	fmt.Fprintf(&b, "#EXT-X-MAP:URI=%q\n", initSegmentName(s.container))
	for n, cut := range s.measuredMKVCuts {
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s\n", (cut.end - cut.start).Seconds(), s.segName(n))
	}
	if s.measuredMKVEOF {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.Bytes()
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

func (s *Session) addMeasuredMatroska(r *run, chunk fmp4Chunk, final bool) (bool, error) {
	cr := r.chunks
	s.mu.Lock()
	if s.closed || s.cur != r || r.stopped {
		s.mu.Unlock()
		return true, nil
	}
	n := r.next()
	start := s.segStart(n)
	segDur := s.segDur
	if n == 0 && s.measuredMKVOpening > 0 {
		segDur = s.measuredMKVOpening
	}
	first := r.produced == 0
	var boundary time.Duration
	if n < len(s.measuredMKVCuts) {
		boundary = s.measuredMKVCuts[n].end
	}
	s.mu.Unlock()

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
	if !final && chunk.end < boundary-matroskaCutTolerance {
		return false, nil
	}
	path := filepath.Join(cr.dir, fmt.Sprintf("seg-%05d.mkv", n))
	if err := assembleChunks(path, ContainerMatroska, cr.sl.pending, s.removals.remove); err != nil {
		return false, err
	}
	cr.sl.pending = nil
	return s.publishMeasuredMatroska(r, path, matroskaCut{start, chunk.end})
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
			cut.end < prev.end-matroskaCutTolerance || cut.end > prev.end+matroskaCutTolerance {
			return false, fmt.Errorf("transcode: Matroska segment %d differs from the published cut", n)
		}
	}
	if cut.end <= cut.start || n > len(s.measuredMKVCuts) {
		return false, fmt.Errorf("transcode: invalid Matroska cut for segment %d", n)
	}
	if s.liveTarget == 0 {
		// Allow variation in later GOP lengths without changing the target
		// duration after a player has read the playlist.
		s.establishLiveTargetLocked(max(12*time.Second, 2*(cut.end-cut.start)))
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
	s.progressedLocked(r)
	return r.stopped, nil
}
