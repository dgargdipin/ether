package transcode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sockerr"
)

// HasBufferedPosition reports whether a seek can reuse an already published segment.
func (s *Session) HasBufferedPosition(at time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.measuredArchive {
		return !s.closed && !s.inputFailed && at >= 0 &&
			len(s.archiveEnds) > 0 && at < s.archiveEnds[len(s.archiveEnds)-1]
	}
	return !s.closed && s.segmentPublishedLocked(0, s.segForOffsetLocked(at))
}

// ArchiveRangeComplete reports whether a subsequent provider range can be
// opened without interrupting production of this range.
func (s *Session) ArchiveRangeComplete() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.measuredArchive {
		return s.archiveEOF
	}
	return s.total > 0 && s.segmentPublishedLocked(0, s.total-1)
}

// ServeSegment implements core.HLSSession. n == InitSegment serves the fMP4
// init segment. For DASH sessions it serves the first representation.
func (s *Session) ServeSegment(w http.ResponseWriter, r *http.Request, n int) {
	if !s.acceptMediaGeneration(w, r) {
		return
	}
	if n == InitSegment {
		s.serveInit(w, r, 0)
		return
	}
	if s.measuredArchive {
		s.mu.Lock()
		listed := n >= 0 && n < len(s.archiveEnds)
		s.mu.Unlock()
		if !listed {
			http.NotFound(w, r)
			return
		}
	}
	s.serveSegment(w, r, 0, n)
}

// serveSegment writes segment n of track t, waiting for ffmpeg and
// restarting it when n is behind or far ahead of the encoder.
func (s *Session) serveSegment(w http.ResponseWriter, r *http.Request, t, n int) {
	requested := time.Now()
	s.mu.Lock()
	if t < 0 || t >= len(s.done) || n < 0 || (s.total > 0 && n >= s.total) {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	pull := pullRequest{at: requested, seek: s.recoverySeekAt, input: s.input, epoch: s.clientPullEpoch}
	readyAtRequest := s.done[t][n]
	// An EVENT client can prefetch a little past the measured prefix while
	// a replacement run is rebuilding it. Bound how far it can wait ahead.
	if s.measuredMKV && n >= len(s.measuredMKVCuts) &&
		(s.measuredMKVEOF || n-len(s.measuredMKVCuts) > s.restartLimit()) {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if t < len(s.rungs) && !s.rungWithinAdaptiveCapLocked(t) {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet {
		s.noteStartupRequestLocked("segment", t, n, &s.firstMediaRequested)
	}
	if s.adaptiveHLS && r.Method == http.MethodGet && s.cur != nil && s.cur.track == t {
		s.adaptiveLastRequest = s.m.now()
	}
	if s.beginMediaReadLocked(r.Method) {
		defer s.mediaReads.Add(-1)
	}
	s.mu.Unlock()
	warm := s.resumeSession(n)
	if r != nil && r.Method == http.MethodGet {
		s.mu.Lock()
		s.resumePlayhead = warm != nil
		s.mu.Unlock()
	}
	if warm != nil {
		warm.serveSegment(w, r, t, n)
		// The resume session serves this session's player. Its delivered
		// output is this session's evidence, and stays so after the child
		// is retired (#780: Plex dropped every timeline of a resumed copy).
		if warm.PlaybackDelivered() {
			s.mu.Lock()
			s.playbackDelivered = true
			s.mu.Unlock()
		}
		return
	}
	// A long wait keeps bytes flowing to the player (segment_padding.go).
	var pw *paddedSegmentWriter
	var padC <-chan time.Time
	if unit := segmentPadding(s.container); unit != nil && !s.archiveInput && !s.measuredMKV && !s.isDASH() && r.Method == http.MethodGet && r.Header.Get("Range") == "" {
		pw = &paddedSegmentWriter{ResponseWriter: w, unit: unit}
		w = pw
		defer pw.finish()
		tick := time.NewTicker(segmentPadEvery)
		defer tick.Stop()
		padC = tick.C
	}
	waitStart := time.Now()
	timeout := time.NewTimer(s.m.opts.segmentTimeout)
	defer timeout.Stop()
	restarts := 0
	s.mu.Lock()
	s.reqSeq++
	seq := s.reqSeq
	s.mu.Unlock()
	tracked := false
	var delivery *segmentDeliveryEvidence
	trackDelivery := func(last int, seek bool, timing *firstSegmentTiming) {
		if r.Method != http.MethodGet {
			return
		}
		if delivery == nil {
			delivery = &segmentDeliveryEvidence{}
			r = r.WithContext(context.WithValue(r.Context(), segmentDeliveryEvidenceKey{}, delivery))
			if s.writingSegments == nil {
				s.writingSegments = make(map[*segmentDeliveryEvidence]struct{})
			}
			s.writingSegments[delivery] = struct{}{}
		}
		*delivery = segmentDeliveryEvidence{
			last: last, generation: s.budgetGeneration, seq: seq, seek: seek, timing: timing,
			adopt: tracked && (s.encoderPlayheadLocked() == n ||
				(s.oldestFetchLocked() == n && !s.encoderHeadLocked(n))),
		}
	}
	superseded := false
	waitingRun := 0
	defer func() {
		if !tracked && delivery == nil {
			return
		}
		s.mu.Lock()
		if tracked {
			s.endFetchLocked(t, n)
		}
		delete(s.writingSegments, delivery)
		s.mu.Unlock()
	}()
	for {
		if r.Context().Err() != nil {
			return
		}
		s.mu.Lock()
		if s.startupFailed {
			s.mu.Unlock()
			s.writeMediaStartError(w, "segment", t, n, errPlaybackStart)
			return
		}
		if s.closed {
			s.mu.Unlock()
			if waitingRun != 0 || superseded {
				s.writeMediaStartError(w, "segment", t, n, errStartSuperseded)
			} else {
				http.Error(w, "session closed", http.StatusGone)
			}
			return
		}
		superseded = superseded || (waitingRun != 0 && waitingRun != s.runSeq)
		stale := superseded || seq < s.movedBy
		if stale && tracked {
			// A newer seek owns the encoder. Drop this fetch so it cannot
			// keep the playhead on the position the player left.
			s.endFetchLocked(t, n)
			tracked = false
		}
		seekSegment := n
		if s.measuredMKV {
			// The end of the last measured segment is the furthest safe
			// restart point. Produce through it to discover later cuts.
			seekSegment = min(n, len(s.measuredMKVCuts))
		}
		if seekSegment == n && !stale && r.Method == http.MethodGet && s.tracksPlayheadLocked(t) {
			if !tracked {
				s.beginFetchLocked(t, n)
				tracked = true
			}
			if !s.segmentPublishedLocked(t, n) {
				s.notePlayheadLocked(t, n)
			}
		}
		if n < len(s.replaySegments) && !stale && s.replayOpeningActiveLocked(t) && !s.done[t][n] {
			data := s.replaySegments[n]
			// Start the same continuous run at zero so the first uncached
			// segment continues the original mux clock.
			if s.cur == nil && !s.pendingStart && r.Method == http.MethodGet {
				s.wantTrack = 0
				if err := s.startRunForLocked(0, false, "replayed opening"); err != nil {
					s.log.Warn("cannot continue replayed HLS opening", "err", err)
					s.mu.Unlock()
					http.Error(w, "could not start segment producer", http.StatusServiceUnavailable)
					return
				}
			}
			trackDelivery(n, false, nil)
			revision := s.runSeq
			s.mu.Unlock()
			s.setSegmentHeaders(w)
			armSegmentDeadline(w)
			s.serveCounted(w, r, s.segName(n), time.Time{}, bytes.NewReader(data), t, n, revision, outputRevision{})
			return
		}
		// Both a missing response component and a missing opening fragment
		// are producer demand serviced by the same wait.
		files, availability, dependency, seek := s.segmentFilesLocked(t, n)
		if availability == segmentRetry {
			s.mu.Unlock()
			continue
		}
		if missing := s.startupBufferDependencyLocked(t, n); missing >= 0 && missing != n {
			if s.segmentPublishedLocked(t, missing) {
				delete(s.done[t], missing)
				s.broadcastLocked()
			}
			availability = segmentPending
			dependency = missing
			if !s.startupWaitLogged {
				s.startupWaitLogged = true
				s.log.Warn("holding first HLS media response for startup buffer", "segment", n, "track", t, "required", s.startupSegments)
			}
		}
		if availability == segmentReady {
			s.log.Debug("segment ready to send", "segment", n, "track", t,
				"planned_duration", s.liveDurationLocked(t, n), "ready_after", time.Since(waitStart), "restarts", restarts)
			var timing *firstSegmentTiming
			if r.Method == http.MethodGet {
				timing = s.firstSegmentTimingLocked(t, n, time.Since(waitStart))
			}
			if r.Method == http.MethodGet {
				generation := s.budgetGeneration
				s.throttleLocked()
				if generation != s.budgetGeneration {
					s.mu.Unlock()
					continue
				}
			}
			trackDelivery(max(n, files[len(files)-1].index), seek, timing)
			deliveryRequest := r
			if readyAtRequest && !stale {
				deliveryRequest = r.WithContext(withPullRequest(r.Context(), pull))
			}
			if s.serveFilesLocked(w, deliveryRequest, files, t, n) {
				return
			}
			continue
		}
		if dependency != n {
			seekSegment = dependency
			if s.measuredMKV {
				seekSegment = min(seekSegment, len(s.measuredMKVCuts))
			}
		}
		waitTail := availability == segmentFinalizing
		if stale && !waitTail && !s.replacementCoversSegmentLocked(t, dependency) {
			s.mu.Unlock()
			s.writeMediaStartError(w, "segment", t, n, errStartSuperseded)
			return
		}

		if errors.Is(s.failErr, errHardwareDevice) || errors.Is(s.failErr, errNoContinuation) {
			err := s.failErr
			s.mu.Unlock()
			s.writeMediaStartError(w, "segment", t, n, err)
			return
		}
		if s.inputFailed {
			s.mu.Unlock()
			s.writeMediaStartError(w, "segment", t, n, errInputExhausted)
			return
		}
		if s.endSeg >= 0 && n > s.endSeg && (s.total == 0 || n >= s.total) {
			// A known VOD playlist still listing n is not past the
			// title. A previous run's window EOF must restart, not 404.
			s.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		// Cached media requires no encoder work. A delayed request for an
		// old representation must not switch the current video encoder.
		// Audio shares the active video run and never chooses its rung.
		previousTrack := s.wantTrack
		handoffFetch := s.handoff != nil && s.handoff.track == t
		if !handoffFetch && !waitTail && !stale && r.Context().Err() == nil && r.Method == http.MethodGet {
			if !s.isDASH() || t != s.audioTrackLocked() {
				s.wantTrack = t
				if s.isDASH() {
					s.videoRequested = true
				}
			}
		}
		if r.Method != http.MethodGet &&
			(s.cur == nil || s.cur.track != t) {
			s.mu.Unlock()
			http.Error(w, "rendition not active", http.StatusServiceUnavailable)
			return
		}
		var dwell *time.Timer
		// Only the oldest outstanding fetch may move the encoder. A request
		// for a segment the encoder has already raced to is a buffer fill,
		// not a seek, and must not abandon the segment the client is on.
		if r.Method == http.MethodGet && !s.measuredArchive && !stale && !handoffFetch && !waitTail && s.needsRestartLocked(seekSegment) {
			if !s.mayMoveEncoderLocked(t, n, tracked) {
				s.throttleLocked()
				s.mu.Unlock()
				w.Header().Set("Retry-After", "1")
				http.Error(w, "segment is ahead of the playhead", http.StatusServiceUnavailable)
				return
			}
			// The cap covers the empty position and what follows it, never
			// a segment before it: a seek back there still has media.
			if s.emptyRuns >= emptyRestartCap && seekSegment >= s.emptyAt && (s.lastReal < 0 || seekSegment > s.lastReal) && !s.segmentPublishedLocked(t, seekSegment) {
				s.mu.Unlock()
				s.log.Warn("segment unavailable after empty restarts", "segment", n, "lastReal", s.lastReal, "emptyAt", s.emptyAt)
				http.Error(w, "segment unavailable", http.StatusBadGateway)
				return
			}
			if left := s.rungDwellLocked(r.Method == http.MethodGet && r.Header.Get("Range") == "", n); left > 0 {
				// Another rung's run is inside its dwell: wait it out
				// instead of restarting the encoder now.
				s.wantTrack = previousTrack // pending/canceled probes must not steer chaining
				s.throttleLocked()
				dwell = time.NewTimer(left)
			} else {
				// A throttle resume would first start at the
				// old lead (the copy ran ahead and stopped), and this request
				// would start again. One rung switch counted as two runs.
				if restarts >= 2 {
					err := s.failErr
					s.mu.Unlock()
					s.log.Warn("segment unavailable after restarts", "segment", n, "err", err)
					http.Error(w, "segment unavailable", http.StatusBadGateway)
					return
				}
				restarts++
				s.seekRampSeg = seekSegment
				s.movedBy = seq
				why := "fetch ahead"
				if s.cur != nil && (seekSegment < s.cur.startSeg || seekSegment < s.cur.next()) {
					why = "fetch behind"
				} else if s.indexedMKVSeekAheadLocked(seekSegment) {
					s.log.Debug("restarting indexed Matroska copy for seek", "segment", seekSegment,
						"producer_next", s.cur.next(), "request_ms", time.Since(waitStart).Milliseconds())
				}
				if err := s.tryStartRunWithDemandLocked(r.Context(), seekSegment, s.failures > 0, why); err != nil {
					s.mu.Unlock()
					if err == errStartSuperseded {
						superseded = true
						continue
					}
					if r.Context().Err() == nil {
						s.writeMediaStartError(w, "segment", t, n, err)
					}
					return
				}
			}
		} else {
			s.throttleLocked()
		}
		waitingRun = 0
		if s.pendingStart {
			waitingRun = s.runSeq
		}
		ch := s.changed
		s.mu.Unlock()
		var dwellC <-chan time.Time
		if dwell != nil {
			dwellC = dwell.C
		}
		for padded := true; padded; {
			padded = false
			select {
			case <-ch:
			case <-dwellC:
			case <-padC:
				// Padding is not progress: keep waiting for the same change.
				waited := time.Since(waitStart)
				if pw.committed && waited >= s.m.opts.segmentPadLimit {
					stopTimer(dwell)
					s.log.Warn("segment still not ready after padding; aborting the request", "segment", n, "waited", waited)
					return // finish aborts the committed response
				}
				if pw.committed || waited >= segmentPadAfter {
					pw.pad(s)
					if pw.err != nil {
						stopTimer(dwell)
						return
					}
				}
				padded = true
			case <-r.Context().Done():
				stopTimer(dwell)
				return
			case <-timeout.C:
				stopTimer(dwell)
				s.log.Warn("timed out waiting for segment", "segment", n)
				http.Error(w, "timed out waiting for segment", http.StatusGatewayTimeout)
				return
			}
		}
		stopTimer(dwell)
	}
}

// startupBufferDependencyLocked returns the first missing fragment of the
// opening lead, or -1 when the window is complete or does not apply.
func (s *Session) startupBufferDependencyLocked(t, n int) int {
	if !s.waitsForStartupBufferLocked(t, n) {
		return -1
	}
	end := s.startupBufferEndLocked()
	for i := n; i < end; i++ {
		if !s.segmentPublishedLocked(t, i) {
			return i
		}
		if i != n {
			if _, err := os.Stat(s.trackSegPath(t, i)); errors.Is(err, os.ErrNotExist) {
				return i
			}
		}
	}
	return -1
}

func (s *Session) waitsForStartupBufferLocked(t, n int) bool {
	return n == s.startupSegment && s.startupSegments > 1 && !s.liveInput &&
		!s.startupBuffered[t] && !s.replayOpeningActiveLocked(t)
}

func (s *Session) startupBufferEndLocked() int {
	end := s.startupSegment + s.startupSegments
	if s.total > 0 {
		end = min(end, s.total)
	} else if s.measuredMKVEOF {
		end = min(end, len(s.measuredMKVCuts))
	}
	return end
}

// emptyAliasSize reports whether an in-GOP placeholder segment is written
// for HLS containers whose players join fragments into a single stream: a
// positive size when placeholders exist, 0 when aliases duplicate the
// covering segment directly (MPEG-TS, DASH). The fMP4 placeholder's exact
// size varies with the track, so it is matched structurally (isEmptyFMP4),
// not by size; only a file larger than emptyFMP4MaxSize is taken as a real
// segment without parsing it.
func (s *Session) emptyAliasSize() int64 {
	if s.isDASH() {
		return 0
	}
	switch s.container {
	case ContainerMatroska:
		return emptyClusterSize
	case ContainerFMP4:
		return 1
	default:
		return 0
	}
}

// emptyFragmentLocked is the placeholder bytes for in-GOP segment n of the
// primary track: an empty fMP4 fragment (with a valid traf/tfdt at n's start)
// or an empty Matroska Cluster. Callers write it in place of repeating the
// covering GOP.
func (s *Session) emptyFragmentLocked(t, n int) []byte {
	if s.container == ContainerMatroska {
		return emptyCluster(s.segStart(n) + matroskaOrigin)
	}
	track := s.fmp4VideoTrack
	if s.fmp4ResetTracks[t] {
		_, edits := s.clockLocked(n, t)
		edit, ok := edits["vide"]
		if !ok {
			edit, ok = edits["soun"]
		}
		if ok {
			track = emptyFMP4Tracks{TrackID: edit.id, Timescale: edit.scale}
		}
	}
	base := emptyFMP4DecodeTime(s.segStart(n), track.Timescale)
	return emptyFMP4(uint32(n+1), track, base)
}

func isEmptyFMP4(b []byte) bool {
	top, err := readBoxes(b, 0, len(b))
	if err != nil || len(top) != 3 || top[0].typ != "styp" || top[1].typ != "moof" || top[2].typ != "mdat" {
		return false
	}
	if top[2].end-top[2].start > 8 {
		return false // mdat with samples is not an empty placeholder
	}
	kids, err := readBoxes(b, top[1].start+top[1].hdr, top[1].end)
	if err != nil {
		return false
	}
	sawTfdt := false
	for _, k := range kids {
		if k.typ != "traf" {
			continue
		}
		grandkids, err := readBoxes(b, k.start+k.hdr, k.end)
		if err != nil {
			return false
		}
		samples := 0
		for _, g := range grandkids {
			switch g.typ {
			case "tfdt":
				sawTfdt = true
			case "trun":
				p := g.payload(b)
				if len(p) >= 8 {
					samples += int(binary.BigEndian.Uint32(p[4:]))
				}
			}
		}
		if samples != 0 {
			return false
		}
	}
	return sawTfdt
}

// coveringSegLocked is the latest segment at or before n that holds a
// real GOP (not an empty alias placeholder), or -1 if none is still on disk.
func (s *Session) coveringSegLocked(t, n int) int {
	if t < 0 || t >= len(s.done) {
		return -1
	}
	for k := n; k >= 0 && s.done[t][k]; k-- {
		if k < n && s.fmp4Inits[clockScope{t, k + 1}].reset {
			break // a fresh decoder cannot use a GOP from the preceding clock
		}
		path := s.trackSegPath(t, k)
		st, err := os.Stat(path)
		if err != nil {
			return -1
		}
		switch s.container {
		case ContainerMatroska:
			if st.Size() > emptyClusterSize {
				return k
			}
		case ContainerFMP4:
			if st.Size() > emptyFMP4MaxSize {
				return k
			}
			file, err := openMuxOutput(path)
			if err != nil {
				return -1
			}
			var buf [emptyFMP4MaxSize + 1]byte
			n, err := io.ReadFull(file, buf[:])
			file.Close()
			if err == nil {
				return k // the file grew beyond the placeholder size
			}
			if err != io.EOF && err != io.ErrUnexpectedEOF {
				return -1
			}
			if !isEmptyFMP4(buf[:n]) {
				return k
			}
		default:
			if st.Size() > 0 {
				return k
			}
		}
	}
	return -1
}

func stopTimer(t *time.Timer) {
	if t != nil {
		t.Stop()
	}
}

// tracksPlayheadLocked reports whether a fetch of track t shares the
// timeline index. DASH audio uses the same segment numbers as video.
func (s *Session) tracksPlayheadLocked(int) bool { return true }

// beginFetchLocked records provisional encoder demand for a GET.
func (s *Session) beginFetchLocked(t, n int) {
	if s.inflight == nil {
		s.inflight = map[int]int{}
	}
	s.inflight[n]++
	if s.inflightTracks == nil {
		s.inflightTracks = map[int]map[int]int{}
	}
	if s.inflightTracks[n] == nil {
		s.inflightTracks[n] = map[int]int{}
	}
	s.inflightTracks[n][t]++
	if !s.segmentPublishedLocked(t, n) {
		s.notePlayheadLocked(t, n)
	}
	if s.log != nil {
		s.log.Info("segment fetch", "segment", n, "playhead", s.encoderPlayheadLocked(), "oldest", s.oldestFetchLocked())
	}
}

// endFetchLocked drops a finished or abandoned GET and lets a waiting seek
// take the playhead.
func (s *Session) endFetchLocked(t, n int) {
	if tracks := s.inflightTracks[n]; tracks != nil {
		if tracks[t] > 1 {
			tracks[t]--
		} else {
			delete(tracks, t)
		}
		if len(tracks) == 0 {
			delete(s.inflightTracks, n)
		}
	}
	if s.inflight[n] > 1 {
		s.inflight[n]--
	} else {
		delete(s.inflight, n)
	}
	prev := s.encoderPlayheadLocked()
	if s.inflight[s.fetchHead] == 0 {
		s.hasFetchHead = false
		if oldest := s.oldestFetchLocked(); oldest >= 0 && (!s.encoderHeadLocked(oldest) || s.blockedSeekLocked(oldest)) {
			s.fetchHead, s.hasFetchHead = oldest, true
		}
	}
	if s.encoderPlayheadLocked() != prev && s.changed != nil {
		s.broadcastLocked()
	}
}

func (s *Session) encoderPlayheadLocked() int {
	if s.hasFetchHead {
		return s.fetchHead
	}
	return s.lastReq
}

// blockedSeekLocked reports that fetch n is where the player now is,
// although the encoder-head rule would hold the playhead: a fetch waits
// on its own track at n, no older open fetch waits on the encoder, and n is past the
// playhead's restart window. A seek that lands inside a copy's lead is
// served from disk and leaves the playhead behind; the first segment the
// paused run has not written is then the one the player waits on. Holding
// the playhead there keeps the throttle pausing the run that must write it,
// and the fetch never completes. An older fetch of published media is
// delivery, not a wait: AVPlayer stops reading the body of the newest
// segment once its forward buffer is full and already asks for the next one
// (#778). A head fetch whose segment is already published on the requested
// track (the client still on an earlier segment) does not qualify, so it
// still cannot evict the playhead.
func (s *Session) blockedSeekLocked(n int) bool {
	if n <= s.lastReq+s.restartLimit() || !s.fetchWaitsLocked(n) {
		return false
	}
	for m, c := range s.inflight {
		if c > 0 && m < n && s.fetchWaitsLocked(m) {
			return false
		}
	}
	return true
}

// fetchWaitsLocked distinguishes a request waiting on its own track from
// delivery of media already on disk. Another DASH track being published must
// not hide a missing video/audio segment or an older outstanding wait.
func (s *Session) fetchWaitsLocked(n int) bool {
	if tracks, ok := s.inflightTracks[n]; ok {
		for t, count := range tracks {
			if count > 0 && !s.segmentPublishedLocked(t, n) {
				return true
			}
		}
		return false
	}
	// Without track information, retain the conservative segment-level check.
	return !s.publishedAnyLocked(n)
}

// publishedAnyLocked reports that some track has published segment n.
func (s *Session) publishedAnyLocked(n int) bool {
	for t := range s.done {
		if s.segmentPublishedLocked(t, n) {
			return true
		}
	}
	return false
}

// notePlayheadLocked follows demand before delivery so a seek can wake or
// restart the producer while the confirmed playback window stays intact.
func (s *Session) notePlayheadLocked(t, n int) {
	prev := s.encoderPlayheadLocked()
	published := s.segmentPublishedLocked(t, n)
	restart := s.needsRestartLocked(n)
	head := s.encoderHeadLocked(n)
	decision := "hold"
	if !published && restart && !head {
		s.fetchHead, s.hasFetchHead = n, true
		decision = "seek"
	} else if s.blockedSeekLocked(n) {
		s.fetchHead, s.hasFetchHead = n, true
		decision = "blocked"
	} else if oldest := s.oldestFetchLocked(); oldest >= 0 && !s.encoderHeadLocked(oldest) {
		s.fetchHead, s.hasFetchHead = oldest, true
		decision = "oldest"
	}
	if s.traceOn() {
		s.log.Info("playhead", "segment", n, "decision", decision, "prev", prev, "playhead", s.encoderPlayheadLocked(), "oldest", s.oldestFetchLocked(), "published", published, "needsRestart", restart, "encoderHead", head)
	}
	if s.encoderPlayheadLocked() != prev && s.changed != nil {
		s.broadcastLocked()
	}
}

// encoderHeadLocked reports that n is at or behind the encoder and far
// enough ahead of the playhead that adopting it would evict the segment
// the client is still on. A real seek lands beyond the encoder.
func (s *Session) encoderHeadLocked(n int) bool {
	// With throttling off, the segment a client fetches is the playhead
	// even when the encoder has already passed it.
	if s.m == nil || s.m.opts.maxAhead <= 0 || s.segDur <= 0 {
		return false
	}
	if n <= s.lastReq+s.restartLimit() {
		return false
	}
	for t := range s.done {
		if s.segmentPublishedLocked(t, n) {
			return true
		}
	}
	r := s.cur
	if r == nil || r.finished || r.stopped || r.maxDone < 0 {
		return false
	}
	tip := r.maxDone
	if next := r.next(); next-1 > tip {
		tip = next - 1
	}
	return n <= tip+s.restartLimit() && !s.indexedMKVSeekAheadLocked(n)
}

func (s *Session) segmentPublishedLocked(t, n int) bool {
	if t < 0 || t >= len(s.done) {
		return false
	}
	return s.done[t][n]
}

// confirmPlayhead applies eviction and recovery state after a GET has
// actually written media. An older response cannot undo a newer seek.
func (s *Session) confirmPlayheadLocked(n int, seq uint64, adopt bool) {
	if s.closed || seq < s.movedBy || seq <= s.playheadSeq {
		return
	}
	if adopt {
		prev := s.lastReq
		s.lastReq, s.playheadSeq = n, seq
		if n > prev+3 || n < prev-3 {
			s.recoverySeekAt = time.Now()
			s.completedDeliveries = nil
		}
	}
}

func (s *Session) oldestFetchLocked() int {
	oldest := -1
	for n, c := range s.inflight {
		if c <= 0 {
			continue
		}
		if oldest < 0 || n < oldest {
			oldest = n
		}
	}
	return oldest
}

// mayMoveEncoderLocked reports whether this request is the playhead fetch.
// A newer segment request waits; it does not restart ffmpeg at the encoder head.
func (s *Session) mayMoveEncoderLocked(t, n int, tracked bool) bool {
	if !tracked {
		return true
	}
	if !s.segmentPublishedLocked(t, n) && s.needsRestartLocked(n) && !s.encoderHeadLocked(n) {
		return true
	}
	return n == s.oldestFetchLocked()
}

// restartLimit is how many segments ahead of the encoder a request may be
// before it is a seek.
func (s *Session) restartLimit() int {
	ahead := 2
	if s.m != nil && s.segDur > 0 {
		if n := int(s.m.opts.restartAhead / s.segDur); n > ahead {
			ahead = n
		}
	}
	return ahead
}

// needsRestartLocked decides between waiting for the running ffmpeg and
// restarting it at n: wait when n is at or a little ahead of the encoder,
// restart when n is behind the run's start, far ahead, or nothing runs.
func (s *Session) needsRestartLocked(n int) bool {
	if s.liveRecovering || s.headerRecovering || s.retryRecovering || s.skipProbing {
		return false
	}
	if s.pendingStart && s.pendingSegment == n && s.pendingTrack == s.wantTrack {
		return false
	}
	r := s.cur
	if r == nil || r.finished || r.stopped {
		return true
	}
	if r.track != s.wantTrack {
		return true // the client switched rungs: re-encode from n there
	}
	if n < r.startSeg || n < r.next() {
		// Behind the run's start, or already passed by it (pruned).
		return true
	}
	return n > r.next()+s.restartLimit() || s.indexedMKVSeekAheadLocked(n)
}

// An indexed Plex Android Matroska copy can start at the requested GOP.
// Waiting through the usual 24 seconds of media makes a short skip buffer
// while the old producer reads GOPs the client has already skipped.
func (s *Session) indexedMKVSeekAheadLocked(n int) bool {
	r := s.cur
	if !s.androidMatroskaHLS || s.container != ContainerMatroska || s.archiveInput ||
		!s.plan.Keyframed() || r == nil || !r.spec.Decision.VideoCopy {
		return false
	}
	next := r.next()
	if n <= next+1 || s.segStart(n)-s.segStart(next) <= 4*time.Second || s.inflight[n] == 0 || !s.fetchWaitsLocked(n) {
		return false
	}
	for older := range s.inflight {
		if older < n && s.fetchWaitsLocked(older) {
			return false
		}
	}
	return true
}

// A displaced fetch can follow a matching run within its normal delivery
// window. It must never move the playhead or select a rendition again.
func (s *Session) replacementCoversSegmentLocked(track, n int) bool {
	audio := track == s.audioTrackLocked()
	if s.pendingStart && (audio || track == s.pendingTrack) &&
		n >= s.pendingSegment && n-s.pendingSegment <= s.restartLimit() {
		return true
	}
	for _, r := range []*run{s.cur, s.handoff} {
		if r != nil && !r.finished && !r.stopped && (track == r.track || (audio && r == s.cur)) &&
			n >= r.next() && n-r.next() <= s.restartLimit() {
			return true
		}
	}
	return false
}

// rungDwellLocked protects the sole encoder from rendition probes. Completed
// delivery followed by the next media GET is playback progress, in either
// direction. Holding an upshift for eight seconds after delivering two seconds
// of video starves the player just as surely as holding a downshift.
func (s *Session) rungDwellLocked(media bool, n int) time.Duration {
	r := s.cur
	if r == nil || r.finished || r.stopped || r.err != nil || r.track == s.wantTrack || s.m.opts.rungDwell <= 0 {
		return 0
	}
	// A client with an explicit startup lead has not committed to a rendition
	// until that rendition's leading segments have been delivered together.
	// Do not make its first request on a new rendition sit behind the probe
	// dwell; the startup buffer itself prevents an incomplete handoff.
	if media && n == s.startupSegment && s.startupSegments > 1 && !s.liveInput && !s.startupBuffered[s.wantTrack] {
		return 0
	}
	// The eager base encoder is not yet a player choice. Honor the first
	// requested rendition immediately, including init-first HLS startup.
	// A restart increments runSeq, so this cannot excuse repeated probes.
	if s.runSeq == 1 && s.deliveredCount == 0 {
		return 0
	}
	if s.deliveredTrack == r.track && s.deliveredCount > 0 {
		// HLS players can reject a downloaded chunk and request the same
		// media sequence from a different variant. That replacement is as
		// urgent as the next chunk. Older requests still count as probes.
		first := s.deliveredSeg + 1
		if !s.isDASH() {
			first = s.deliveredSeg
		}
		if media && n >= first && n <= s.deliveredSeg+s.aheadLimit() {
			return 0
		}
		// fMP4/DASH players load initialization before the next media GET.
		// Permit one such switch after delivery on the active track. Once
		// switched, that evidence belongs to the old track, so further init
		// probes still wait until the new track actually delivers media.
		if !media {
			return 0
		}
	}
	if left := s.m.opts.rungDwell - s.goodput.now().Sub(r.started); left > 0 {
		return left
	}
	return 0
}

// serveInit writes the init segment of track t, waiting for ffmpeg to
// write it.
func (s *Session) serveInit(w http.ResponseWriter, r *http.Request, t int) {
	file := filepath.Base(r.URL.Path)
	if _, bare, ok := splitMediaGeneration(file); ok {
		file = bare
	}
	version := fmp4InitVersion(file)
	s.mu.Lock()
	if !hasInitSegment(s.container) || t < 0 || t >= len(s.done) {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if t < len(s.rungs) && !s.rungWithinAdaptiveCapLocked(t) {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet {
		s.noteStartupRequestLocked("init", t, InitSegment, &s.firstInitRequested)
	}
	if s.adaptiveHLS && r.Method == http.MethodGet {
		if s.cur != nil && s.cur.track == t {
			s.adaptiveLastRequest = s.m.now()
		}
		s.adaptiveInitRequests++
		defer func() {
			s.mu.Lock()
			s.adaptiveInitRequests--
			s.mu.Unlock()
		}()
	}
	if s.beginMediaReadLocked(r.Method) {
		defer s.mediaReads.Add(-1)
	}
	s.mu.Unlock()
	timeout := time.NewTimer(s.m.opts.segmentTimeout)
	defer timeout.Stop()
	s.mu.Lock()
	s.reqSeq++
	seq := s.reqSeq
	s.mu.Unlock()
	restarted := false
	superseded := false
	waitingRun := 0
	for {
		if r.Context().Err() != nil {
			return
		}
		s.mu.Lock()
		if s.startupFailed {
			s.mu.Unlock()
			s.writeMediaStartError(w, "init", t, InitSegment, errPlaybackStart)
			return
		}
		if s.closed {
			s.mu.Unlock()
			if waitingRun != 0 || superseded {
				s.writeMediaStartError(w, "init", t, InitSegment, errStartSuperseded)
			} else {
				http.Error(w, "session closed", http.StatusGone)
			}
			return
		}
		superseded = superseded || (waitingRun != 0 && waitingRun != s.runSeq)
		name := s.initFileLocked(t)
		if version > 0 {
			name = s.fmp4InitVersions[clockScope{t, version}]
			if name == "" {
				s.mu.Unlock()
				http.NotFound(w, r)
				return
			}
		} else if s.fmp4ResetTracks[t] {
			// The original URI is still used by media before the reset.
			if init := s.fmp4Inits[clockScope{track: t}]; init.path != "" && !init.reset {
				name = init.path
			}
		}
		if name != "" {
			work, err := s.encoder.reserve(1)
			if err != nil {
				s.mu.Unlock()
				s.writeFileDeliveryError(w, "init", t, InitSegment, err)
				return
			}
			defer work[0].finish()
			// Open under the lock: a newer run's init may replace (and
			// delete) this one as soon as the lock is released, and the
			// open handle keeps serving the bytes the lookup chose.
			f, err := os.Open(filepath.Join(s.dir, name))
			if err == nil && s.emptyAliasSize() > 0 && r.Method == http.MethodGet {
				s.reqSeq++
				evidence := &segmentDeliveryEvidence{seq: s.reqSeq, generation: s.budgetGeneration}
				r = r.WithContext(context.WithValue(r.Context(), segmentDeliveryEvidenceKey{}, evidence))
			}
			revision := s.runSeq
			s.mu.Unlock()
			if err == nil {
				defer f.Close()
				if s.serveOpened(w, r, f, t, InitSegment, revision) == nil {
					return
				}
			}
			http.Error(w, "init segment missing", http.StatusInternalServerError)
			return
		}
		if errors.Is(s.failErr, errHardwareDevice) || errors.Is(s.failErr, errNoContinuation) {
			err := s.failErr
			s.mu.Unlock()
			s.writeMediaStartError(w, "init", t, InitSegment, err)
			return
		}
		if s.inputFailed {
			s.mu.Unlock()
			s.writeMediaStartError(w, "init", t, InitSegment, errInputExhausted)
			return
		}
		// A DASH player requests initialization before media. Selecting a
		// lazy video representation must start it here; waiting for its
		// first media request otherwise deadlocks startup. Audio shares the
		// current video run and must never select another video rung.
		// Native FFmpeg-based players open init resources with Range: bytes=0-.
		// These requests must wait for the running encoder just like a normal
		// GET; rejecting them while the header is being written breaks cold
		// playback. They may observe the active run, but never select or start
		// another rendition merely to answer a probe.
		//
		// Exception: for HLS, a ranged GET is how native players always open
		// the EXT-X-MAP init, so it follows the lazy-selection path below like
		// an unranged GET (wantTrack, dwell, startRunLocked). Treating it as
		// a probe deadlocked every lazy rung: the player asks for no media
		// segment until the init succeeds. Only DASH keeps the ranged-probe
		// guard; non-GET requests stay probes on both protocols.
		probe := r.Method != http.MethodGet || (s.isDASH() && r.Header.Get("Range") != "" && (s.cur != nil || s.runSeq > 0))
		selectTrack := !s.isDASH() || t != s.audioTrackLocked()
		stale := superseded || (selectTrack && seq < s.movedBy)
		activeTrack := (s.cur != nil && !s.cur.finished && !s.cur.stopped && (!selectTrack || s.cur.track == t)) ||
			(s.pendingStart && (!selectTrack || s.pendingTrack == t))
		if (probe || stale) && !activeTrack {
			s.mu.Unlock()
			if stale {
				s.writeMediaStartError(w, "init", t, InitSegment, errStartSuperseded)
			} else {
				http.Error(w, "initialization not ready", http.StatusServiceUnavailable)
			}
			return
		}
		previousTrack := s.wantTrack
		if selectTrack && !restarted && !probe && !stale {
			s.wantTrack = t
		}
		var dwell *time.Timer
		if (s.cur == nil || s.cur.finished || s.cur.stopped || (selectTrack && s.cur.track != t)) && !restarted && !probe && !stale && !s.pendingStart && !s.headerRecovering && !s.retryRecovering && !s.skipProbing {
			left := s.rungDwellLocked(false, s.lastReq)
			if s.isDASH() && selectTrack && !s.videoRequested && s.runSeq <= 1 {
				// No video was requested yet: the initial quality choice
				// has no active rendition to protect with a dwell.
				left = 0
			}
			if left > 0 {
				// A rendition probe for another rung's init segment waits
				// out the running rung's dwell (see rungDwellLocked).
				s.wantTrack = previousTrack // pending/canceled probes must not steer chaining
				dwell = time.NewTimer(left)
			} else {
				restarted = true
				if selectTrack {
					s.movedBy = seq
				}
				start := s.lastReq
				// The rounded final DASH slot may contain only trailing
				// audio. An init-only rendition switch still needs video
				// headers, so start one slot earlier and let the slotter
				// publish the tail alias from that run.
				if s.isDASH() && s.total > 1 && start >= s.total-1 {
					start = s.total - 2
				}
				if start < 0 {
					start = 0
				}
				if err := s.tryStartRunWithDemandLocked(r.Context(), start, s.failures > 0, "rendition init"); err != nil {
					s.mu.Unlock()
					if err == errStartSuperseded {
						superseded = true
						continue
					}
					if r.Context().Err() == nil {
						s.writeMediaStartError(w, "init", t, start, err)
					}
					return
				}
			}
		}
		waitingRun = 0
		if s.pendingStart {
			waitingRun = s.runSeq
		}
		ch := s.changed
		s.mu.Unlock()
		var dwellC <-chan time.Time
		if dwell != nil {
			dwellC = dwell.C
		}
		select {
		case <-ch:
		case <-dwellC:
		case <-r.Context().Done():
			stopTimer(dwell)
			return
		case <-timeout.C:
			stopTimer(dwell)
			http.Error(w, "timed out waiting for init segment", http.StatusGatewayTimeout)
			return
		}
		stopTimer(dwell)
	}
}

// A run can append either overflow fragment in a later poll. Wait until
// it can no longer extend this track's tail or the entire allowance is published.
func (s *Session) tailSettledLocked(track, n, tailEnd int) bool {
	if tailEnd == n+hlsTailOverflow {
		return true
	}
	for _, r := range []*run{s.cur, s.handoff} {
		if r != nil && r.track == track && !r.finished && !r.stopped && r.startSeg <= n+hlsTailOverflow {
			return false
		}
	}
	return !s.pendingStart || s.pendingTrack != track || s.pendingSegment > n+hlsTailOverflow
}

// serveFilesLocked opens all chosen components before releasing the session lock.
// It returns false only when a missing component must be produced again.
func (s *Session) serveFilesLocked(w http.ResponseWriter, r *http.Request, files []segmentComponent, t, n int) bool {
	work, err := s.encoder.reserve(1)
	if err != nil {
		s.mu.Unlock()
		s.writeFileDeliveryError(w, "segment", t, n, err)
		return true
	}
	defer work[0].finish()
	var opened [1 + hlsTailOverflow]*os.File
	for i, file := range files {
		f, err := os.Open(file.path)
		if errors.Is(err, os.ErrNotExist) {
			delete(s.done[t], file.index)
			if file.index > n {
				if s.tailRepairEnd == nil {
					s.tailRepairEnd = make(map[int]int)
				}
				s.tailRepairEnd[t] = files[len(files)-1].index
			}
			s.broadcastLocked()
			s.mu.Unlock()
			return false
		}
		if err != nil {
			s.mu.Unlock()
			http.Error(w, "segment unavailable", http.StatusServiceUnavailable)
			return true
		}
		opened[i] = f
		defer f.Close()
	}
	if r.Method == http.MethodGet && s.waitsForStartupBufferLocked(t, n) {
		if s.startupBuffered == nil {
			s.startupBuffered = make(map[int]bool)
		}
		s.startupBuffered[t] = true
	}
	revision := s.runSeq
	s.mu.Unlock()
	if len(files) == 1 {
		if err := s.serveOpened(w, r, opened[0], t, n, revision); err != nil {
			http.Error(w, "segment unavailable", http.StatusServiceUnavailable)
		}
		return true
	}
	var buf bytes.Buffer
	var mod time.Time
	revisions := sha256.New()
	allVersioned := true
	for _, f := range opened[:len(files)] {
		st, err := f.Stat()
		if err == nil {
			rev := revisionOfOutput(f, st)
			allVersioned = allVersioned && rev != (outputRevision{})
			_, _ = revisions.Write(rev[:])
			if data := s.cachedOutput(f, st, rev); data != nil {
				buf.Write(data)
			} else {
				_, err = io.CopyN(&buf, f, st.Size())
			}
			if st.ModTime().After(mod) {
				mod = st.ModTime()
			}
		}
		if err != nil {
			http.Error(w, "segment unavailable", http.StatusServiceUnavailable)
			return true
		}
	}
	s.setSegmentHeaders(w)
	armSegmentDeadline(w)
	var rev outputRevision
	if allVersioned {
		rev = outputRevision(revisions.Sum(nil))
	}
	s.serveCounted(w, r, filepath.Base(files[0].path), mod, bytes.NewReader(buf.Bytes()), t, n, revision, rev)
	return true
}

func (s *Session) writeFileDeliveryError(w http.ResponseWriter, resource string, track, segment int, err error) {
	if !errors.Is(err, ErrEncoderCapacity) {
		err = errSessionStopped
	}
	s.writeMediaStartError(w, resource, track, segment, err)
}

type segmentDeliveryEvidenceKey struct{}

// A discarded suffix may still be on the wire. Its delivery can prove
// playback happened, but cannot confirm the replacement bytes reached the client.
type segmentDeliveryEvidence struct {
	last        int
	generation  uint64
	retired     bool // guarded by Session.mu
	seq         uint64
	seek, adopt bool
	timing      *firstSegmentTiming
}

// serveCounted is http.ServeContent with delivery goodput measured over
// the write phase only (the wait for ffmpeg already happened).
func (s *Session) serveCounted(w http.ResponseWriter, r *http.Request, name string, mod time.Time, content io.ReadSeeker, t, n, revision int, rev outputRevision) {
	contentRequest := validateOutputRange(w, r, rev)
	padded, _ := w.(*paddedSegmentWriter)
	if s.diagnosticsEnabled {
		dw := &diagnosticWriter{ResponseWriter: w, session: s, track: t, segment: n, resource: name}
		defer dw.finish()
		w = dw
	}

	if r.Method != http.MethodGet {
		http.ServeContent(w, contentRequest, name, mod, content)
		return
	}
	// Range requests can prove playback, including when If-Range falls back
	// to a full body. Keep them out of sequential bitrate sampling.
	sample := n != InitSegment && r.Header.Get("Range") == ""
	size, err := content.Seek(0, io.SeekEnd)
	if err == nil {
		_, err = content.Seek(0, io.SeekStart)
	}
	if err != nil {
		http.ServeContent(w, contentRequest, name, mod, content)
		return
	}
	cw := &countingWriter{ResponseWriter: w}
	var start time.Time
	if sample {
		cw.ctx = r.Context()
		cw.beginTCP()
		start = s.goodput.now()
	}
	http.ServeContent(cw, contentRequest, name, mod, content)
	result := segmentDeliveryResult{
		status: cw.status, expected: size, accepted: cw.bytes,
		err: cw.err, revision: revision, completeMedia: cw.status == http.StatusOK,
	}
	if result.status == http.StatusPartialContent {
		// ServeContent includes the multipart framing in Content-Length.
		// Require that entire body before treating any range as evidence.
		result.expected, _ = strconv.ParseInt(cw.Header().Get("Content-Length"), 10, 64)
		result.completeMedia = cw.Header().Get("Content-Range") == fmt.Sprintf("bytes 0-%d/%d", size-1, size)
	}
	if result.err == nil {
		result.err = r.Context().Err()
	}
	if sample {
		result.duration = s.goodput.now().Sub(start)
		result.backlog, result.stall = cw.finishTCP()
	}
	s.completeSegmentDelivery(r, padded, t, n, result, sample)
}

type segmentDeliveryResult struct {
	status        int
	completeMedia bool
	expected      int64
	accepted      int64
	err           error
	revision      int
	duration      time.Duration
	backlog       int
	stall         sockerr.TCPStallKind
}

func (d segmentDeliveryResult) complete() bool {
	return d.err == nil && d.expected > 0 && d.accepted == d.expected
}

func (s *Session) completeSegmentDelivery(r *http.Request, padded *paddedSegmentWriter, t, n int, d segmentDeliveryResult, sample bool) {
	full := d.completeMedia && d.complete()
	if padded != nil && padded.committed {
		padded.complete = full && padded.err == nil
		if !padded.complete {
			return
		}
	}
	if !d.complete() || !core.PlaybackMediaDelivered(r.Method, true, d.status, d.accepted) {
		return
	}
	s.mu.Lock()
	evidence, _ := r.Context().Value(segmentDeliveryEvidenceKey{}).(*segmentDeliveryEvidence)
	if s.closed || ((evidence == nil || n == InitSegment) && s.runSeq != d.revision) {
		s.mu.Unlock()
		return
	}
	var event *RemoteDeliveryEvent
	var timing *firstSegmentTiming
	defer func() {
		s.mu.Unlock()
		s.logFirstSegmentSent(timing)
		if event != nil {
			s.m.notifyRemoteDelivery(*event)
		}
	}()
	if n != InitSegment {
		s.playbackDelivered = true
	}
	if evidence != nil {
		if evidence.retired || evidence.generation != s.budgetGeneration {
			return
		}
		if full {
			s.confirmAliasLocked(t, n, evidence.seq, evidence.seek)
		}
		if n != InitSegment {
			// A complete range response confirms demand for this segment.
			// Decoder continuity still requires the whole representation.
			s.confirmPlayheadLocked(n, evidence.seq, evidence.adopt)
			defer func() {
				s.throttleLocked()
				s.pruneLocked()
			}()
		}
		timing = evidence.timing
	}
	if req, ok := r.Context().Value(pullRequestKey{}).(pullRequest); ok && full {
		s.recordClientPullLocked(req, time.Now(), t, n, d.accepted)
	}
	if !full || !sample {
		return
	}
	if remoteDelivery(r) {
		s.goodput.add(d.accepted, d.duration)
		if s.m != nil {
			segDur := s.segDur
			if s.plan != nil {
				if d := s.plan.Dur(n); d > 0 {
					segDur = d
				}
			}
			mediaKbps := 0
			idx := t
			if s.isDASH() {
				idx = rungForDashTrack(t)
			}
			if idx >= 0 && idx < len(s.rungs) {
				mediaKbps = s.rungs[idx].avgKbps
			}
			if mediaKbps <= 0 && segDur > 0 {
				mediaKbps = int(float64(d.accepted*8) / segDur.Seconds() / 1000)
			}
			isAudio := s.isDASH() && t == s.audioTrackLocked()
			bufferFilling := !isAudio && (s.deliveredCount < 3 || (s.deliveredTrack == t && n != s.deliveredSeg+1))
			event = &RemoteDeliveryEvent{
				SessionID:        s.id,
				RemoteAddr:       r.RemoteAddr,
				Bytes:            d.accepted,
				Duration:         d.duration,
				SegDuration:      segDur,
				MediaBitrateKbps: mediaKbps,
				TCPBacklogBytes:  d.backlog,
				TCPStall:         d.stall,
				BufferFilling:    bufferFilling,
			}
		}
	}
	// Audio, retries, stale representations and overlapping requests cannot
	// manufacture sequential video progress or drain another rung's buffer.
	if n >= s.lastReq-3 && n <= s.lastReq+512 {
		if s.completedDeliveries == nil {
			s.completedDeliveries = map[int]map[int]bool{}
		}
		if s.completedDeliveries[t] == nil {
			s.completedDeliveries[t] = map[int]bool{}
		}
		s.completedDeliveries[t][n] = true
		for k := range s.completedDeliveries[t] {
			if k < s.lastReq-3 || k > s.lastReq+512 {
				delete(s.completedDeliveries[t], k)
			}
		}
	}
	if s.cur != nil && s.cur.track == t && (!s.isDASH() || t != s.audioTrackLocked()) {
		if s.deliveredCount == 0 || s.deliveredTrack != t || n != s.deliveredSeg+1 {
			if s.deliveredCount > 0 && s.deliveredTrack == t && n <= s.deliveredSeg {
				return
			}
			s.deliveredCount = 0
		}
		s.deliveredTrack, s.deliveredSeg = t, n
		s.deliveredCount++
	}
	// React to delivery evidence now, even when encoding is paused ahead.
	s.maybeGovernLocked()
}

// initFileLocked is the current init segment file of track t, relative
// to the session dir ("" none).
func (s *Session) initFileLocked(t int) string {
	if s.isDASH() {
		return s.dash.inits[t]
	}
	if t >= 0 && t < len(s.initFiles) && s.initFiles[t] != "" {
		return s.initFiles[t]
	}
	if t == 0 {
		return s.initFile
	}
	return ""
}

func (s *Session) setSegmentHeaders(w http.ResponseWriter) {
	ct := "video/mp2t"
	switch {
	case s.isDASH():
		ct = "application/octet-stream" // as PMS serves DASH segments
	case s.container == ContainerFMP4:
		ct = "video/mp4"
	case s.container == ContainerMatroska:
		ct = "video/x-matroska"
		if s.androidMatroskaHLS {
			ct = "video/MP2T"
		}
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
}

// serveOpened writes segment n (or the init segment) from an open file.
func (s *Session) serveOpened(w http.ResponseWriter, r *http.Request, f *os.File, t, n, revision int) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	s.setSegmentHeaders(w)
	name := filepath.Base(f.Name())
	if n == InitSegment {
		name = initSegmentName(s.container)
		if s.androidMatroskaHLS && s.container == ContainerMatroska {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
	}
	armSegmentDeadline(w)
	rev := revisionOfOutput(f, st)
	var content io.ReadSeeker = f
	if r.Method != http.MethodHead {
		if data := s.cachedOutput(f, st, rev); data != nil {
			content = bytes.NewReader(data)
		}
	}
	s.serveCounted(w, r, name, st.ModTime(), content, t, n, revision, rev)
	return nil
}

// cachedOutput retains completed muxer files for repeated reads. FFmpeg still
// publishes to the session's run directory, which also backs cache misses.
func (s *Session) cachedOutput(f *os.File, st os.FileInfo, rev outputRevision) []byte {
	if s.m == nil || s.m.opts.memoryCache == nil || rev == (outputRevision{}) {
		return nil
	}
	// Very large responses can stream from the file without first buffering
	// their entire contents and competing with source reads.
	if st.Size() > 16<<20 {
		return nil
	}
	key := rev.cacheKey(f.Name())
	return s.m.opts.memoryCache.Load(key, st.Size(), func(b []byte) error {
		_, err := f.ReadAt(b, 0)
		return err
	})
}

// segmentWriteTimeout bounds delivering one finished segment. Servers have
// no WriteTimeout (direct play lasts hours), so without it a client that
// stops reading would hold the request goroutine and the open segment file
// (which Windows then cannot delete on session cleanup) forever. A segment
// that takes longer than this is far below playable bitrate anyway.
const segmentWriteTimeout = 5 * time.Minute

// armSegmentDeadline sets the connection write deadline just before a
// segment is written (never before waiting for ffmpeg).
func armSegmentDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(segmentWriteTimeout))
}
