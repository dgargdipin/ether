package plex

import (
	"bytes"
	"context"

	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Server) previewSource(ctx context.Context, ps *frontend.PlaySession, request bool, at *time.Duration) bool {
	provider, ok := s.broker().(frontend.SourceTrickplay)
	return ok && provider.SourceTrickplay(ctx, ps, request, at)
}

func (s *Server) canAdvertisePreview(ctx context.Context, pr *Request, info frontend.MediaInfo, ps *frontend.PlaySession) bool {
	return pr != nil && pr.User != nil && info.Duration > 0 && info.Duration <= frontend.TrickplayMaxDuration &&
		(len(info.Streams) == 0 || info.Video() != nil) && s.previewSource(ctx, ps, false, nil)
}

func previewPending(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	w.Header().Set("Cache-Control", "no-store")
	writeHTTPError(w, http.StatusServiceUnavailable)
}

func (s *Server) trickplayAvailable(id string) bool {
	b := s.broker()
	if s == nil || b == nil || id == "" {
		return false
	}
	return b.TrickplayAvailable(id)
}

func (s *Server) trickplayBIF(id string) ([]byte, bool) {
	b := s.broker()
	if s == nil || b == nil || id == "" {
		return nil, false
	}
	return b.TrickplayBIF(id)
}

func (s *Server) trickplayFrame(id string, at time.Duration) ([]byte, bool) {
	b := s.broker()
	if s == nil || b == nil || id == "" {
		return nil, false
	}
	return b.TrickplayFrame(id, at)
}

func (s *Server) cancelTrickplay(id string) {
	b := s.broker()
	if s == nil || b == nil || id == "" {
		return
	}
	b.CancelTrickplay(id)
}

// handleIndexBIF serves the sparse BIF snapshot for a currently available
// part. Like direct part requests, it is scoped to the authenticated
// viewer's active playback session.
func (s *Server) handleIndexBIF(w http.ResponseWriter, r *http.Request) {
	key, ps, ok := s.indexPart(r)
	if !ok || chi.URLParam(r, "index") != "sd" {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if s.previewSource(r.Context(), ps, false, nil) {
		s.servePreviewIndex(w, r, key, ps)
		return
	}
	data, ok := s.trickplayBIF(frontend.TrickplayCacheKey(ps))
	if !ok || len(data) == 0 {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if raw := r.URL.Query().Get("interval"); raw != "" {
		interval, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || interval < 10_000 {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		if interval > 10_000 {
			data = resampleBIF(data, time.Duration(interval)*time.Millisecond)
			if len(data) == 0 {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, fmt.Sprintf("%s.bif", key), s.now(), bytes.NewReader(data))
}

func resampleBIF(data []byte, interval time.Duration) []byte {
	b, err := frontend.ParseBIF(data)
	if err != nil || b.Len() == 0 {
		return nil
	}
	frames := make([]frontend.BIFFrame, 0, b.Len())
	var last time.Duration
	for i := 0; i < b.Len(); i++ {
		at := b.Time(i)
		if i > 0 && at-last < interval {
			continue
		}
		frames = append(frames, frontend.BIFFrame{Time: at, JPEG: b.Frame(i)})
		last = at
	}
	out, err := frontend.MarshalBIF(frames)
	if err != nil {
		return nil
	}
	return out
}

func (s *Server) cancelTrickplayIfIdle(ps *frontend.PlaySession) {
	if ps == nil || ps.Resolution == nil || s.playback() == nil {
		return
	}
	releaseID := frontend.TrickplayCacheKey(ps)
	if releaseID == "" {
		return
	}
	idle := true
	for _, active := range s.playback().Sessions() {
		if active != nil && active.Resolution != nil && frontend.TrickplayCacheKey(active) == releaseID {
			idle = false
			break
		}
	}
	if idle {
		s.cancelTrickplay(releaseID)
	}
}

// handleIndexFrame serves a single generated JPEG frame. Offset is
// expressed in milliseconds, matching Plex Web's indexes/{index}/{offset}
// request form.
func (s *Server) handleIndexFrame(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "part"), 10, 64)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	ms, err := strconv.ParseInt(chi.URLParam(r, "offset"), 10, 64)
	if err != nil || ms < 0 {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	s.serveIndexFrame(w, r, id, chi.URLParam(r, "index"), ms)
}

func (s *Server) serveIndexFrame(w http.ResponseWriter, r *http.Request, partID int64, index string, offsetMS int64) {
	_, ps, ok := s.indexPartByID(r, partID)
	if !ok || index != "sd" || offsetMS < 0 || (ps.Info.Duration > 0 && offsetMS >= ps.Info.Duration.Milliseconds()) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	at := time.Duration(offsetMS) * time.Millisecond
	pending := s.previewSource(r.Context(), ps, true, &at)
	frame, ok := s.trickplayFrame(frontend.TrickplayCacheKey(ps), at)
	if !ok {
		if pending {
			previewPending(w)
			return
		}
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	data, ct, err := s.transformPhoto(r, frame, "image/jpeg")
	if err != nil {
		writeHTTPError(w, http.StatusBadGateway)
		return
	}
	setArtworkHeaders(w.Header(), ct)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Add("Vary", "X-Plex-Product")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// indexPart resolves a virtual part to the active session for this viewer,
// applying the same title visibility and playback policy as handlePart.
func (s *Server) indexPart(r *http.Request) (frontend.RatingKey, *frontend.PlaySession, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "part"), 10, 64)
	if err != nil {
		return 0, nil, false
	}
	return s.indexPartByID(r, id)
}

func (s *Server) indexPartByID(r *http.Request, id int64) (frontend.RatingKey, *frontend.PlaySession, bool) {
	pr := FromContext(r.Context())
	if pr.User == nil || s.playback() == nil || s.catalog() == nil {
		return 0, nil, false
	}
	key, wantedReleaseID, found := s.partTitle(id)
	if !found {
		return 0, nil, false
	}
	title, err := s.catalog().Get(r.Context(), key)
	if err != nil || !s.visibleTitle(r.Context(), pr.User, title) {
		return 0, nil, false
	}
	if policy, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !policy.CanPlay(pr.User, pr.ClientCaps(0).Remote, s.now()) {
		return 0, nil, false
	}
	ps, ok := s.playback().SessionFor(pr.User.ID, pr.ClientID, key)
	if s.sessionRuntime() != nil && (!ok || ps == nil || ps.Resolution == nil || (wantedReleaseID != "" && !ps.Resolution.MatchesVersion(wantedReleaseID))) {
		part := s.partSource(pr.User.ID, pr.ClientID, key, wantedReleaseID)
		if !part.Matches && pr.ClientID != "" {
			part = s.partSource(pr.User.ID, "", key, wantedReleaseID)
		}
		if part.Matches {
			ps, ok = part.Session, true
		}
	}
	if (!ok || ps == nil || ps.Resolution == nil || ps.Resolution.Release.ID == "") && pr.User.IsOwner {
		// Monitoring tools such as Tautulli request BIF thumbnails with the
		// owner's token and their own X-Plex-Client-Identifier for any active
		// stream's part.
		for _, active := range s.playback().Sessions() {
			if active == nil || active.Key != key || active.Resolution == nil || active.Resolution.Release.ID == "" {
				continue
			}
			if wantedReleaseID != "" && !active.Resolution.MatchesVersion(wantedReleaseID) {
				continue
			}
			ps, ok = active, true
			break
		}
	}
	if !ok || ps == nil || ps.Resolution == nil || ps.Resolution.Release.ID == "" {
		return 0, nil, false
	}
	if wantedReleaseID != "" && !ps.Resolution.MatchesVersion(wantedReleaseID) {
		return 0, nil, false
	}
	cacheKey := frontend.TrickplayCacheKey(ps)
	return key, ps, cacheKey != ""
}

func (s *Server) previewAvailable(pr *Request, key frontend.RatingKey, release string) bool {
	if s.playback() == nil || pr.User == nil {
		return false
	}
	ps, ok := s.playback().SessionFor(pr.User.ID, pr.ClientID, key)
	if !ok || ps == nil || ps.Resolution == nil || ps.Resolution.Release.ID != release {
		return false
	}
	id := frontend.TrickplayCacheKey(ps)
	return id != "" && (s.previewSource(context.Background(), ps, false, nil) || s.trickplayAvailable(id))
}
