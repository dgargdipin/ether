package plex

import (
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// SelectAutomaticSubtitle applies the same identity-based selection used by
// PUT /library/parts. The caller fences source publication and manual intent;
// this opt-in rule choice must not persist a manual preference.
func (s *Server) SelectAutomaticSubtitle(access frontend.SessionAccess, key frontend.RatingKey, track frontend.StreamInfo) error {
	if s.Closed() || access.Viewer == nil || !track.External || track.Type != "subtitle" {
		return frontend.ErrNotAvailable
	}
	if !frontend.IsPreparedSourceTrack(track.ExternalURL) {
		s.selections.update(access.Viewer.ID, int64(key), func(sel *selection) {
			sel.subtitle, sel.subtitleSet, sel.subtitleStream = -1, true, &track
		})
	}
	s.playIDs.pickSubtitle(playIdentityKey{userID: access.Viewer.ID, clientID: access.Device.ID, key: key}, &track, s.now())
	return nil
}

// subtitleSelectionEcho recognizes only a positive track this client was shown
// selected. Absence of a track is never evidence that an Off request is an echo.
func (s *Server) subtitleSelectionEcho(pr *Request, key frontend.RatingKey, track *frontend.StreamInfo) bool {
	if track == nil || s.playIDs == nil {
		return false
	}
	shown, _ := s.playIDs.shownSubtitles(s.playIdentityFor(pr, key), s.now())
	for _, selected := range shown {
		if sameShownSubtitle(selected, *track) {
			return true
		}
	}
	return false
}

func sameShownSubtitle(a, b frontend.StreamInfo) bool {
	return a.Index == b.Index && a.External == b.External && a.ExternalURL == b.ExternalURL &&
		a.Language == b.Language && a.Codec == b.Codec && a.Forced == b.Forced && a.Title == b.Title
}

// PublishPlayingTranslation records where this client can find its generated
// sidecar without setting a title-wide Plex selection.
func (s *Server) PublishPlayingTranslation(access frontend.SessionAccess, key frontend.RatingKey, sourceID string, track frontend.StreamInfo) {
	if s.Closed() || access.Viewer == nil || s.playIDs == nil {
		return
	}
	identity := playIdentityKey{userID: access.Viewer.ID, clientID: access.Device.ID, key: key}
	s.playIDs.mu.Lock()
	defer s.playIDs.mu.Unlock()
	if e := s.playIDs.entryLocked(identity, s.now()); e != nil {
		e.translationSource, e.translationURL = sourceID, track.ExternalURL
	}
}

func (s *Server) playingTranslatedSubtitle(pr *Request, key frontend.RatingKey) *frontend.PlaySession {
	if s.playIDs == nil || s.playback() == nil {
		return nil
	}
	identity := s.playIdentityFor(pr, key)
	s.playIDs.mu.Lock()
	var sourceID, url string
	if e := s.playIDs.m[identity]; e != nil {
		sourceID, url = e.translationSource, e.translationURL
	}
	s.playIDs.mu.Unlock()
	if sourceID == "" || url == "" {
		return nil
	}
	ps, ok := s.playback().Session(sourceID)
	if !ok || ps == nil || ps.PreparedOnly || ps.UserID != identity.userID || ps.Key != key ||
		(ps.ViewerState != "playing" && ps.ViewerState != "paused") {
		return nil
	}
	if slices.ContainsFunc(ps.Info.Streams, func(st frontend.StreamInfo) bool { return st.ExternalURL == url }) {
		return ps
	}
	return nil
}
