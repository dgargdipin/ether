package plex

import (
	"context"
	"crypto/hmac"
	"image/color"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/go-chi/chi/v5"
)

const accountAvatarPrefix = "/accounts/avatars/"

var accountAvatarPath = regexp.MustCompile(`^` + accountAvatarPrefix + `([0-9]+)/([A-Za-z0-9_-]+)$`)

var plexCloudAvatarPath = regexp.MustCompile(`^/users/[a-f0-9]{16}/avatar$`)

type plexCloudAvatarSource interface {
	FetchPlexCloudAvatar(context.Context, string) ([]byte, string, error)
}

// Plex Web loads account thumbnails in the browser. Publish a URL on the
// connected server's origin so the artwork works as a standalone image and
// any Plex/Gravatar redirects and credentials stay on the server.
func (s *Server) accountAvatarURL(r *http.Request, viewer *frontend.Viewer) string {
	if viewer == nil {
		return ""
	}
	if (!strings.HasPrefix(viewer.Thumb, "/ether/api/profile-photo/") && !strings.EqualFold(FromContext(r.Context()).Product, "Plex Web")) || s.getHost().Artwork == nil {
		return viewer.Thumb
	}
	img, ok := frontend.ViewerAvatarImage(viewer)
	scheme, host := s.requestOrigin(r)
	if !ok || host == "" {
		return viewer.Thumb
	}
	u := url.URL{Scheme: scheme, Host: host, Path: accountAvatarPrefix + strconv.FormatInt(viewer.ID, 10) + "/" + s.accountAvatarSignature(img)}
	return u.String()
}

func (s *Server) accountAvatarSignature(img frontend.Image) string {
	return s.artworkSignature("ether-account-avatar-v1", img.Subject+"\x00"+img.Tag)
}

func (s *Server) handleAccountAvatar(w http.ResponseWriter, r *http.Request) {
	s.serveAccountAvatar(w, r, chi.URLParam(r, "viewer"), chi.URLParam(r, "signature"))
}

func (s *Server) serveAccountAvatar(w http.ResponseWriter, r *http.Request, id, signature string) {
	host := s.getHost()
	viewerID, err := strconv.ParseInt(id, 10, 64)
	if err != nil || viewerID <= 0 || len(signature) != 24 || host.Identity == nil || host.Artwork == nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	viewer, err := host.Identity.ActiveUser(r.Context(), viewerID)
	img, ok := frontend.ViewerAvatarImage(viewer)
	if err != nil || !ok || !hmac.Equal([]byte(signature), []byte(s.accountAvatarSignature(img))) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	s.writeAccountAvatar(w, r, host.Artwork, viewer, img)
}

// Plex Web may hand the photo endpoint a thumb cached from the account
// service. Only match the signed-in viewer's thumb, or a listed account
// the server owner can already see in /accounts.
func (s *Server) serveKnownAccountAvatar(w http.ResponseWriter, r *http.Request, raw string) bool {
	pr := FromContext(r.Context())
	art := s.getHost().Artwork
	if art == nil || pr.User == nil || !strings.EqualFold(pr.Product, "Plex Web") {
		return false
	}
	if img, ok := frontend.ViewerAvatarImage(pr.User); ok && strings.TrimSpace(pr.User.Thumb) == raw {
		s.writeAccountAvatar(w, r, art, pr.User, img)
		return true
	}
	if !pr.User.IsOwner {
		return false
	}
	users, _ := s.listUsers(r.Context())
	for _, viewer := range users {
		if strings.TrimSpace(viewer.Thumb) != raw {
			continue
		}
		if img, ok := frontend.ViewerAvatarImage(&viewer); ok {
			s.writeAccountAvatar(w, r, art, &viewer, img)
			return true
		}
	}
	return false
}

func (s *Server) writeAccountAvatar(w http.ResponseWriter, r *http.Request, art frontend.Artwork, viewer *frontend.Viewer, img frontend.Image) {
	data, contentType, err := art.Read(r.Context(), frontend.ArtworkRequest{Viewer: viewer}, img, frontend.ArtworkTransform{})
	s.writeAccountAvatarPhoto(w, r, data, contentType, err)
}

// Plex Web gets the switcher's Home users from Plex and transcodes their
// public thumbnails through the connected server. These image requests omit
// X-Plex-Product, and profiles need not be local Ether viewers.
func (s *Server) servePlexCloudAvatar(w http.ResponseWriter, r *http.Request, u *url.URL) bool {
	if FromContext(r.Context()).User == nil || u.Scheme != "https" || u.Host != "plex.tv" ||
		u.User != nil || u.Fragment != "" || !plexCloudAvatarPath.MatchString(u.EscapedPath()) {
		return false
	}
	params, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return false
	}
	for key, values := range params {
		if len(values) != 1 || (key != "c" && key != "size") {
			return false
		}
		value, err := strconv.ParseUint(values[0], 10, 64)
		if err != nil || (key == "size" && (value == 0 || value > 2048)) {
			return false
		}
		params.Set(key, strconv.FormatUint(value, 10))
	}
	source, ok := s.getHost().Identity.(plexCloudAvatarSource)
	if !ok {
		return false
	}
	thumb := url.URL{Scheme: "https", Host: "plex.tv", Path: u.Path, RawQuery: params.Encode()}
	data, contentType, err := source.FetchPlexCloudAvatar(r.Context(), thumb.String())
	s.writeAccountAvatarPhoto(w, r, data, contentType, err)
	return true
}

func (s *Server) writeAccountAvatarPhoto(w http.ResponseWriter, r *http.Request, data []byte, contentType string, err error) {
	if err != nil || len(data) == 0 {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	data, contentType, err = s.transformAccountAvatar(r, data, contentType)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	writeArtworkBytes(w, r, data, contentType, "private, max-age=300")
}

func (s *Server) transformAccountAvatar(r *http.Request, data []byte, contentType string) ([]byte, string, error) {
	if r.URL.Path != "/photo/:/transcode" {
		return s.transformPhoto(r, data, contentType)
	}
	q := r.URL.Query()
	blur, _ := strconv.Atoi(photoQueryValue(q, "blur"))
	filters := kitimages.RasterFilters{Blur: max(0, min(blur, 100))}
	if background := photoQueryValue(q, "background"); q.Has("opacity") && len(background) == 6 {
		if rgb, err := strconv.ParseUint(background, 16, 24); err == nil {
			opacity, _ := strconv.Atoi(photoQueryValue(q, "opacity"))
			filters.Opacity = max(0, min(opacity, 100))
			filters.Background = color.RGBA{R: uint8(rgb >> 16), G: uint8(rgb >> 8), B: uint8(rgb), A: 255}
		}
	}
	format := androidPhotoOutputFormat(r)
	width, height := photoDimensions(r)
	if format == "" && (width > 0 || height > 0 || filters.Blur > 0 || filters.Background.A != 0) {
		// Plex Web uses a clear avatar in the circle and a softened, dimmed
		// JPEG of the same avatar for the tile behind it.
		switch contentType {
		case "image/png", "image/jpeg", "image/webp", "image/gif":
			format = "jpeg"
		}
	}
	return s.transformPhotoWith(r, data, contentType, format, filters)
}
