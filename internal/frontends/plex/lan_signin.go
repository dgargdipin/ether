package plex

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// lanSignIn resolves the configured viewer for a credential-free local request.
func (s *Server) lanSignIn(r *http.Request, pr *Request) *frontend.User {
	host := s.getHost()
	if pr.Token != "" || carriesPlexToken(r) || pr.Remote || host.LANViewer == nil {
		return nil
	}
	u, err := host.LANViewer(r.Context(), r)
	if err != nil || u == nil || u.IsOwner {
		return nil
	}
	if policy, ok := s.policy().(frontend.UserPolicySource); ok {
		u = policy.UserPolicy(u)
	}
	if u == nil || u.IsOwner {
		return nil
	}
	// A transcode belongs to the viewer that started it, as with a token.
	if id := transcodeSessionID(r.URL.Path); id != "" {
		if e, ok := s.transcodes.get(id); !ok || e.userID != u.ID {
			return nil
		}
	}
	return u
}

// carriesPlexToken checks presence so empty, whitespace-only and repeated
// credentials cannot activate the tokenless sign-in path.
func carriesPlexToken(r *http.Request) bool {
	for name := range r.Header {
		if strings.EqualFold(name, "X-Plex-Token") || strings.EqualFold(name, "Authorization") {
			return true
		}
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return true
	}
	for name := range query {
		if strings.EqualFold(name, "X-Plex-Token") {
			return true
		}
	}
	return false
}
