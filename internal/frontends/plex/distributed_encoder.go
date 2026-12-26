package plex

import (
	"context"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// SegmentedEncoder is an opt-in trusted host seam implemented by the shared broker.
// Starts occur only after existing Plex authentication, owner gates, preparation
// and admission. The broker must revalidate the exact source revision and retain
// uncertain execution responsibility. It may choose local execution only before
// remote allocation; a returned error is never permission for Plex to retry local.
// Session/Stop true means the broker owns responsibility, even when Session is
// nil because start is pending. Transport errors must never turn true into false.
type SegmentedEncoder = frontend.SegmentedEncoder

// usePlexEncoder installs an optional broker independent of playbackBroker.
// Keep it installed while releasing a mount: clearing playbackBroker does not
// relinquish pending remote encoder responsibility. Nil preserves local behavior.
func (s *Server) usePlexEncoder(encoder SegmentedEncoder) {
	s.plexEncoderMu.Lock()
	s.plexEncoder = encoder
	s.plexEncoderMu.Unlock()
}
func (s *Server) currentPlexEncoder() SegmentedEncoder {
	s.plexEncoderMu.RLock()
	defer s.plexEncoderMu.RUnlock()
	return s.plexEncoder
}
func (s *Server) startPlexHLS(ctx context.Context, viewer *frontend.User, playID, id string, req frontend.HLSRequest) (frontend.HLSSession, error) {
	req.ActivitySourceID = playID
	if viewer != nil {
		req.MediaOwnerAlive = s.mediaOwnerCheck(id, playID, viewer.ID, 0)
	}
	if len(req.TextSubtitleStreams) > 0 {
		if keyer, ok := s.playback().(frontend.PlaybackSourceKeyer); ok {
			req.TextSubtitleSource = keyer.SourceKey(playID)
		}
	}
	// The owner turned video re-encoding off for this viewer's account: offer
	// the primary rung only, as the session broker does for other frontends.
	// Plex starts its streams here and never passed that on, so a copied
	// stream could still list re-encoded lower-quality rungs.
	if p, ok := s.policy().(frontend.VideoTranscodingPolicy); ok && viewer != nil && !req.LiveInput && p.VideoTranscodingDisabled(viewer) {
		req.LadderVideoCodecs = []string{}
	}
	if encoder := s.currentPlexEncoder(); encoder != nil {
		return encoder.StartSegmentedHLS(ctx, viewer, playID, id, req)
	}
	transcoder := s.transcoder()
	if transcoder == nil {
		return nil, frontend.ErrNotAvailable
	}
	playback := s.playback()
	// A standalone host has no segmented broker to attach the source
	// revision. Bind it to the exact admitted source URL, which changes
	// with the playback generation, before enabling opening reuse.
	if playback != nil && !req.LiveInput && req.ReleaseID != "" {
		if ps, ok := playback.Session(playID); ok && ps != nil && ps.SourceReleaseID() == req.ReleaseID &&
			req.InputURL != "" && playback.InputURL(playID) == req.InputURL {
			req.ReplaySource = frontend.PlaybackSourceRevision(ps)
		}
	}
	req.WaitForEncoder = true
	if viewer != nil {
		req.EncoderViewer = viewer.Username
	}
	if req.InputLease != nil || req.LiveInput {
		return transcoder.StartHLS(ctx, req)
	}
	// Single-node Plex starts here without a segmented broker. Reserve the
	// same producer scope so retirement can wait for the local reads to drain.
	lease, err := frontend.ReservePlaybackEncoderInput(ctx, playback, playID)
	if err != nil {
		return nil, err
	}
	req.InputLease = lease
	session, err := transcoder.StartHLS(ctx, req)
	if lease != nil && (err != nil || session == nil) {
		lease.SealInput()
	}
	return session, err
}

// A local encoder can outlive the request and its underlying play. It keeps
// the identity it was started with even if a new decision reuses its public ID.
func (s *Server) mediaOwnerCheck(id, playID string, viewerID int64, clip frontend.RatingKey) func() bool {
	return func() bool {
		binding, ok := s.transcodes.table.Get(id)
		if !ok || binding.UserID != viewerID || binding.PlayID != playID {
			return false
		}
		if clip != 0 {
			return binding.Key == clip
		}
		if playback := s.playback(); playback != nil {
			ps, ok := playback.Session(playID)
			return ok && ps != nil && ps.UserID == viewerID && ps.Key == binding.Key
		}
		return false
	}
}

func (s *Server) plexMediaSession(r *http.Request, id string) (frontend.HLSSession, *transcodeEntry) {
	pr := FromContext(r.Context())
	entry, ok := s.transcodes.get(id)
	if !ok || pr.User == nil || entry.userID != pr.User.ID || entry.playID == "" {
		return nil, nil
	}
	hs, ok := s.plexHLSSession(id)
	if !ok || hs == nil {
		return nil, nil
	}
	if local, ok := hs.(frontend.MediaOwnerLiveness); ok && !local.MediaOwnerAlive() {
		if encoder, ok := hs.(frontend.EncoderRetirer); ok {
			_ = encoder.RetireEncoder()
		}
		return nil, nil
	}
	return hs, entry
}

func (s *Server) plexHLSSession(id string) (frontend.HLSSession, bool) {
	if encoder := s.currentPlexEncoder(); encoder != nil {
		if session, owned := encoder.SegmentedHLSSession(id); owned {
			return session, true
		}
	}
	if s.transcoder() == nil {
		return nil, false
	}
	return s.transcoder().Session(id)
}
func (s *Server) stopPlexHLS(id string) {
	if encoder := s.currentPlexEncoder(); encoder != nil && encoder.StopSegmentedHLS(id) {
		return
	}
	if s.transcoder() != nil {
		s.transcoder().Stop(id)
	}
}

// retirePlexHLSForRestart seals the exact old output. Start owns the wait for
// the public ID to become reusable, so a local replacement pays that wait
// only once. Distributed retirement can return pending before a new start.
func (s *Server) retirePlexHLSForRestart(ctx context.Context, id string, old frontend.HLSSession) error {
	if owned, ok := old.(frontend.ContextEncoderRetirer); ok {
		return owned.RetireEncoderContext(ctx)
	}
	if owned, ok := old.(frontend.EncoderRetirer); ok {
		return owned.RetireEncoder()
	}
	s.stopPlexHLS(id)
	return nil
}

// forwardPlexMedia runs only inside an already-authorized public media handler.
// The typed private receiver must replay the ORIGINAL public handler (including
// token/grant/policy middleware); mTLS peer trust is never viewer authorization.
func (s *Server) forwardPlexMedia(w http.ResponseWriter, r *http.Request, id string) bool {
	if forward, ok := s.currentPlexEncoder().(frontend.EncodedMediaForwarder); ok {
		return forward.ForwardEncodedMedia(w, r, id)
	}
	return false
}

// missingPlexMediaID is deliberately narrower than general Plex routing. It is
// eligible only for terminal owner transfer, never local authentication success.
func missingPlexMediaID(r *http.Request) (string, bool) {
	if len(r.Header.Values("X-Ether-Delivery-Hop")) != 0 {
		return "", false
	}
	return strictPlexMediaID(r)
}
func strictPlexMediaID(r *http.Request) (string, bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return "", false
	}
	if r.URL == nil || !capabilityPathOK(r) || len(r.URL.RequestURI()) > 16384 {
		return "", false
	}
	const prefix = "/video/:/transcode/universal/session/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, prefix), "/")
	if len(parts) != 3 {
		return "", false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || len(part) > 128 || sanitizeSessionID(part) != part {
			return "", false
		}
	}
	file := parts[2]
	if file != "index.m3u8" && !isHLSSegmentName(file) && !strings.HasSuffix(file, ".ts") && !strings.HasSuffix(file, ".m4s") && !strings.HasSuffix(file, ".mkv") {
		return "", false
	}
	return parts[0], true
}

func isHLSSegmentName(name string) bool {
	_, ok := frontend.ParseSegmentName(name)
	return ok
}
