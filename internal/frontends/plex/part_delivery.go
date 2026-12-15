package plex

// Direct delivery (server.mediaDelivery): an authorised direct-play part
// read can hand the client a temporary TorBox file URL. The player then
// fetches the bytes directly from the provider.
//
// Ether keeps every decision above the bytes. Both hops below run at the end of
// handlePart, after authorisation, visibility, the viewer's stream limit, broker
// admission and the selection of the exact file that version plays, so a request
// that has not earned the read never learns the link — and the link itself,
// which is signed, never reaches the log.
//
// A URL-authenticated read takes two hops, because a redirected request names the
// URL that redirected it (delivery_grant.go). A request with a credential
// header must also match a client measured to drop that header off-origin.

import (
	"net/http"
	"net/url"

	"github.com/braedonsaunders/ether/internal/frontend"
	clientcaps "github.com/braedonsaunders/ether/internal/frontend/kit/caps"
)

// partDirectDelivery answers r with a redirect when direct delivery is configured
// and this session's file has a live provider URL. It reports whether it answered
// the request; false means the caller serves the bytes.
func (s *Server) partDirectDelivery(w http.ResponseWriter, r *http.Request, sessionID string) bool {
	if !s.cfg().Server.DirectMediaEnabled() {
		frontend.NoteMediaRelay(s.playback(), sessionID, "all apps are set to relay")
		return false
	}
	pr := FromContext(r.Context())
	if pr == nil {
		return false // handlePart has already answered without a request context
	}
	headerCredential := clientcaps.RequestHeaderCredential(r)
	if headerCredential && pr.Capability {
		frontend.NoteMediaRelay(s.playback(), sessionID, "this request uses account headers")
		return false
	}
	if ok, reason := clientcaps.DirectRequestRelayReason(r, "plex", frontend.ClientCaps{Product: pr.Product, Platform: pr.Platform}, true); !ok {
		if reason != "" {
			frontend.NoteMediaRelay(s.playback(), sessionID, reason)
		}
		return false
	}
	if pr.deliveryGrantHop {
		return s.redirectToProvider(w, r, sessionID)
	}
	query := r.URL.Query()
	queryCredential := requestQueryCredential(query)
	if headerCredential && !queryCredential && query.Has(deliveryGrantParam) {
		// The Plex token can survive the same-origin hop. Authentication has
		// already checked it; only a live grant for that viewer may leave Ether.
		// An invalid or replayed grant falls back to the authorized relay.
		if _, ok := s.deliveryGrants.take(query.Get(deliveryGrantParam), r.URL.RequestURI(), pr.User.ID); !ok {
			return false
		}
		return s.redirectToProvider(w, r, sessionID)
	}
	if !queryCredential && !headerCredential {
		// No URL credential of ours to hide: a read authenticated by a stream
		// grant or a read capability keeps relaying in this version.
		return false
	}
	if _, ok := s.directDelivery(r, pr.Remote, sessionID, true); !ok {
		return false
	}
	location := s.deliveryGrants.mint(pr.User.ID, r)
	if location == "" {
		return false
	}
	// A grant is spent the moment it is used, so no cache downstream may answer
	// this redirect a second time.
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, location, http.StatusTemporaryRedirect)
	s.log.Info("part redirected to delivery grant", "session", sessionID)
	return true
}

// redirectToProvider answers the granted second hop with the provider's own URL.
func (s *Server) redirectToProvider(w http.ResponseWriter, r *http.Request, sessionID string) bool {
	link, ok := s.directDelivery(r, FromContext(r.Context()).Remote, sessionID, false)
	if !ok {
		return false
	}
	// A signed link expires, so nothing downstream should hold this answer and
	// hand the client a dead signature later. And no referrer: the URL the player
	// is about to name to the provider carries a grant that is already spent, and
	// the provider's edge has no need to read even that.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, link.URL, http.StatusTemporaryRedirect)
	// The log records which edge the player was sent to, never the signed link.
	s.log.Info("part redirected to provider", "session", sessionID, "provider", link.Provider, "edge", link.Edge)
	return true
}

// directDelivery asks the playback which provider URL this session's file may be
// fetched from. A playback that cannot answer — a remote cluster session, a
// Usenet source, a session that moved to another generation or needs a remux —
// keeps relaying, and answers with its own status (409 included).
func (s *Server) directDelivery(r *http.Request, remote bool, sessionID string, preview bool) (frontend.DirectSourceLink, bool) {
	deliverer, ok := s.playback().(frontend.MediaRedirector)
	if !ok {
		return frontend.DirectSourceLink{}, false
	}
	link, ok := deliverer.MediaRedirect(r.Context(), sessionID, remote, preview, r.Header.Get("Range"))
	if !ok || link.URL == "" {
		return frontend.DirectSourceLink{}, false
	}
	if dest, err := url.Parse(link.URL); err != nil || dest.Host == "" {
		return frontend.DirectSourceLink{}, false
	}
	return link, true
}
