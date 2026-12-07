package plex

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// MPEG-DASH playback for Plex Web and TV apps asking for DASH (protocol=dash,
// start.mpd) in Chromium and Firefox when it cannot direct play. The URL
// layout is the one real PMS uses:
//
//	/video/:/transcode/universal/start.mpd?session={id}&...    static MPD
//	/video/:/transcode/universal/session/{id}/{rep}/header     init segment
//	/video/:/transcode/universal/session/{id}/{rep}/{n}.m4s    media segment n
//
// Representation 0 is video and 1 audio; segments are numbered from 0
// over the whole title, so seeking is just asking for another number.

// handleStartDASH is /video/:/transcode/universal/start.mpd.
func (s *Server) handleStartDASH(w http.ResponseWriter, r *http.Request) {
	if id, ok := manifestRefetchFrom(r.Context()); ok {
		// A native player refetching the manifest it was just handed (see
		// authenticateManifestRefetch): serve the running session's MPD only.
		if hs, ok := s.plexHLSSession(id); ok && hs != nil {
			if ds, isDASH := hs.(frontend.DASHSession); isDASH {
				s.serveStreamManifest(w, r, id, ds.ServeManifest)
				return
			}
		}
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if s.refuseCapability(w, r) {
		return
	}
	if s.handleLiveTVPlayback(w, r) {
		return
	}
	if s.handleExtraPlayback(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), playbackAdmissionTimeout)
	defer cancel()
	admitted := s.admitStart(w, r.WithContext(ctx))
	if admitted == nil {
		return
	}
	ctx = admitted.Context()
	pr := FromContext(ctx)
	unlockOwner, locked := s.lockPlaybackRequest(w, admitted)
	if !locked {
		if pr.User != nil {
			playbackAdmissionInterrupted(w, r, ctx)
		}
		return
	}
	defer unlockOwner()

	if s.transcoder() == nil || s.playback() == nil {
		writePlaybackStatus(w, http.StatusServiceUnavailable)
		return
	}
	p, err := s.parsePlayRequest(r)
	if err != nil {
		writePlaybackStatus(w, http.StatusBadRequest)
		return
	}
	s.logPlaybackStart(r, p)
	if !s.decisionArmed(pr, p.key) {
		// admitStart decided; a stop since then ended this delivery.
		writePlaybackStatus(w, http.StatusBadRequest)
		return
	}
	unlockEncoder, lockErr := s.lockEncoder(ctx, p.sessionID)
	if lockErr != nil {
		playbackAdmissionInterrupted(w, r, ctx)
		return
	}
	defer unlockEncoder()
	if s.playbackOwners.Stale(pr.User.ID, pr.ClientID, p.key, pr.SessionID) {
		writePlaybackStatus(w, http.StatusGone)
		return
	}
	p.protocol = frontend.ProtocolDASH
	p.opts.Protocol = frontend.ProtocolDASH
	if !s.transcodes.claim(p.sessionID, pr.User.ID, pr.ClientID, s.now()) {
		writePlaybackStatus(w, http.StatusForbidden)
		return
	}
	// A slow decision leaves acquisition running. Join that shared flight
	// below; only a completed source failure should short-circuit start.
	if err, failed := s.transcodes.takeFailure(p.sessionID, pr.User.ID, p.key, s.now()); failed && !errors.Is(err, frontend.ErrPrepareSlow) && !errors.Is(err, frontend.ErrPreparing) && !errors.Is(err, frontend.ErrJobsBusy) {
		s.log.Info("start DASH playback failed", "key", p.key, "reason", playbackMessage(err), "err", err, "decision", "remembered")
		s.writeStartErr(w, r, pr, err)
		return
	}
	priorEntry, _ := s.sessionEntryForStart(pr, p.sessionID, p.key)
	startPR := mergeSessionProfile(pr, priorEntry)
	entry, ok := s.transcodes.get(p.sessionID)
	var ps *frontend.PlaySession
	if ok && entry.key == p.key && entry.userID == pr.User.ID {
		ps, ok = s.playback().Session(entry.playID)
		if ok && ps != nil {
			if entry.info.Estimated && !ps.Info.Estimated {
				ok = false
			} else {
				ps = sessionWithInfo(ps, entry.info)
			}
		}
	}
	if !ok || ps == nil || !p.sameSettings(entryExpectedStart(entry)) {
		_, ps, _, err = s.prepare(ctx, startPR, &p)
		if playbackAdmissionInterrupted(w, r, ctx) {
			return
		}
		if err != nil {
			s.log.Info("start DASH playback failed", "key", p.key, "reason", playbackMessage(err), "err", err)
			s.writeStartErr(w, r, pr, err)
			return
		}
		entry, _ = s.transcodes.get(p.sessionID)
		startPR = mergeSessionProfile(pr, entry)
	} else {
		dec, err := s.publishBrokerPlayback(ctx, startPR, replayPlay(p, entry), ps)
		if playbackAdmissionInterrupted(w, r, ctx) {
			return
		}
		if err != nil {
			s.writeStartErr(w, r, pr, err)
			return
		}
		entry.decision = dec
		startPR = mergeSessionProfile(pr, entry)
	}
	cancel()
	ctx = r.Context()
	s.playbackOwners.Bind(pr.User.ID, pr.ClientID, p.key, pr.SessionID, ps.ID, true, s.now())
	preserveStartIdentity(entry, pr, priorEntry)
	entry.localOnly = entry.localOnly || frontend.LocalPlayback(ctx)
	s.transcodes.put(entry)

	dec := entry.decision
	if dec.Kind == frontend.DecisionDirectPlay {
		// The client asked for DASH anyway: remux unless the app override
		// requires video encoding or the DASH target rejects the stream.
		caps := entry.caps
		if s.cfg().Transcode.VideoTranscodingOff() {
			caps.NoVideoTranscode = true
		}
		dec.Kind, dec.VideoCopy, dec.AudioCopy = frontend.DecisionRemux, true, true
		videoOK := !(ps.Info.Video() != nil && caps.EffectiveAlwaysEncodeVideo()) && (dec.VideoCodec == "" || frontend.SegmentedVideoCopyOK(caps, dec.VideoCodec))
		audioOK := len(caps.TranscodeAudioCodecs) == 0 || dec.AudioCodec == "" || slices.Contains(caps.TranscodeAudioCodecs, dec.AudioCodec)
		if !videoOK || !audioOK {
			opts := entry.opts
			opts.DirectPlay = false
			opts.DirectStream = videoOK
			dec = s.transcoder().Decide(ps.Info, caps, opts)
		}
	}
	if existing, ok := s.plexHLSSession(p.sessionID); ok && existing != nil {
		// The MPD spans the whole title whatever the offset, so a repeated
		// start for the same decision keeps the session (and its finished
		// segments); a new decision request starts afresh.
		if ds, isDASH := existing.(frontend.DASHSession); isDASH && entry.started {
			dec = liveSessionDecision(existing, dec)
			s.rebindSessionTranscode(entry)
			s.notePlexEncoder(p.sessionID, frontend.StreamDASH, dec, p.offset)
			s.noteManifestServed(p.sessionID, pr)
			unlockEncoder()
			unlockOwner()
			s.serveStreamManifest(w, r, p.sessionID, ds.ServeManifest)
			return
		}
		s.stopPlexHLS(p.sessionID)
	}
	firstSegmentAt := s.resumeStartHint(ctx, pr, p, entry, priorEntry)
	hs, err := s.startPlexHLS(ctx, pr.User, ps.ID, p.sessionID, frontend.HLSRequest{
		SoftSubtitleStream:  sessionSoftSubtitle(entry, startPR, dec),
		TextSubtitleStreams: s.plexTextTracks(startPR, ps.Info, dec),
		SessionID:           p.sessionID,
		ReleaseID:           ps.SourceReleaseID(),
		InputURL:            s.playback().InputURL(ps.ID),
		NoVideoTranscode:    entry.caps.NoVideoTranscode,
		Info:                ps.Info,
		Decision:            dec,
		StartOffset:         p.offset,
		FirstSegmentAt:      firstSegmentAt,
		Protocol:            frontend.ProtocolDASH,
		PMSDASH:             !strings.EqualFold(strings.TrimSpace(startPR.Product), "Plex Web"),
	})
	if err != nil {
		s.writeStartErr(w, r, pr, err)
		return
	}
	ds, ok := hs.(frontend.DASHSession)
	if !ok {
		s.log.Error("transcoder returned a non-DASH session", "session", p.sessionID)
		s.stopPlexHLS(p.sessionID)
		writePlaybackStatus(w, http.StatusInternalServerError)
		return
	}
	dec = liveSessionDecision(hs, dec)
	s.bindTranscodeStarted(entry, dec, p.offset)
	s.notePlexEncoder(p.sessionID, frontend.StreamDASH, dec, p.offset)
	s.noteManifestServed(p.sessionID, pr)
	unlockEncoder()
	unlockOwner()
	s.serveStreamManifest(w, r, p.sessionID, ds.ServeManifest)
}

// dashSession resolves the session and representation of a segment URL.
func (s *Server) dashSession(w http.ResponseWriter, r *http.Request) (frontend.DASHSession, int, string, bool) {
	if s.transcoder() == nil {
		writeHTTPError(w, http.StatusNotFound)
		return nil, 0, "", false
	}
	id, idOK := routeSessionID(r)
	if idOK && s.forwardPlexMedia(w, r, id) {
		return nil, 0, "", false
	}
	rep, err := strconv.Atoi(chi.URLParam(r, "stream"))
	hs, ok := s.plexHLSSession(id)
	if !idOK || err != nil || rep < 0 || !ok || hs == nil {
		writeHTTPError(w, http.StatusNotFound)
		return nil, 0, "", false
	}
	ds, ok := hs.(frontend.DASHSession)
	if !ok {
		writeHTTPError(w, http.StatusNotFound)
		return nil, 0, "", false
	}
	s.transcodes.touch(id, s.now())
	return ds, rep, id, true
}

// handleDASHInit is session/{session}/{stream}/header.
func (s *Server) handleDASHInit(w http.ResponseWriter, r *http.Request) {
	if ds, rep, id, ok := s.dashSession(w, r); ok {
		w, finish := s.trackTranscodeResponse(w, r, id)
		defer finish()
		ds.ServeInit(w, r, rep)
	}
}

// handleDASHSegment is session/{session}/{stream}/{segment}.m4s.
func (s *Server) handleDASHSegment(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutSuffix(chi.URLParam(r, "segment"), ".m4s")
	n, err := strconv.Atoi(name)
	if !ok || err != nil || n < 0 {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if ds, rep, id, ok := s.dashSession(w, r); ok {
		w, finish := s.trackTranscodeResponse(w, r, id)
		defer finish()
		cw := s.newCountWriter(w, r)
		ds.ServeMedia(cw, r, rep, n)
		cw.finish()
	}
}

// dashDecisionMedia adjusts a transcode decision's Media for DASH the way
// PMS reports it: an mp4 container over protocol dash, with the video and
// the selected audio in separate segment streams. Unselected audio keeps
// the shape applyStreamDecision already returned: the source index, and no
// decision or location. Marking every audio stream segments-audio makes
// Plex Web request a representation that dashReps never builds.
func dashDecisionMedia(m *model.Media) {
	m.Container = "mp4"
	m.Protocol = frontend.ProtocolDASH
	for i := range m.Part {
		part := &m.Part[i]
		part.Container = "mp4"
		part.Protocol = frontend.ProtocolDASH
		for j := range part.Stream {
			st := &part.Stream[j]
			switch st.StreamType {
			case 1:
				st.Location = "segments-video"
			case 2:
				if st.Selected != nil && *st.Selected {
					st.Location = "segments-audio"
				}
			}
		}
	}
}
