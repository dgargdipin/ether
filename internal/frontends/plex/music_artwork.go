package plex

import (
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

func (s *Server) musicParentThumb(keyPath string, parent frontend.TitleParent) string {
	title := frontend.Title{Key: parent.Key, UpdatedAt: parent.UpdatedAt}
	stamp := s.ownerArtworkVersion(&title, frontend.ImagePoster)
	if stamp == "" {
		stamp = imageStamp(&title)
	}
	if parent.Role == frontend.MediaRoleArtist {
		stamp = s.posterStamp(stamp)
	}
	return keyPath + "/thumb/" + stamp
}

func (s *Server) serveMusicCover(w http.ResponseWriter, r *http.Request, title *frontend.Title, element string, width int) {
	ctx := frontend.WithoutArtworkMetadata(frontend.WithNoContainerExpand(r.Context()))
	r = r.WithContext(ctx)
	pr := FromContext(ctx)
	if photoQueryValue(r.URL.Query(), "minSize") == "1" {
		_, height := photoDimensions(r)
		width = max(width, height)
	}
	width = min(width, 4000)
	write := func(data []byte, ct string, err error) bool {
		if err != nil || len(data) == 0 || ctx.Err() != nil {
			return false
		}
		data, ct, err = s.transformPhoto(r, data, ct)
		if err != nil || len(data) == 0 {
			return false
		}
		w.Header().Add("Vary", "X-Plex-Product")
		w.Header().Add("Vary", "X-Plex-Token")
		writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
		return true
	}
	if s.tryMusicCover(r, title, element, width, write) {
		return
	}
	// A track may have a cover of its own that has since become unavailable.
	// Resolve its album and artist under the same outer viewer as the track.
	var parents []frontend.RatingKey
	if track, ok := title.MusicTrack(); ok {
		parents = []frontend.RatingKey{track.Album.Key, track.Artist.Key}
	} else if s.plexTypeFor(ctx, title) == plexBaseAlbum {
		// A track without its own cover can point directly at the album URL.
		// Retain the artist fallback when the request starts there.
		artist := title.ShowKey
		for _, parent := range title.MediaParents {
			if parent.Role == frontend.MediaRoleArtist && parent.Key != 0 {
				artist = parent.Key
				break
			}
		}
		parents = []frontend.RatingKey{artist}
	}
	for _, key := range parents {
		if key == 0 || key == title.Key || ctx.Err() != nil {
			continue
		}
		if parent, err := s.kindItem(ctx, pr, key); err == nil && s.canSeePluginTitle(ctx, pr.User, parent) &&
			s.tryMusicCover(r, parent, "thumb", width, write) {
			return
		}
	}
	// Keep a temporary failure retryable. No image bytes have been written.
	w.Header().Set("Cache-Control", "private, no-store")
	writeHTTPError(w, http.StatusNotFound)
}

func (s *Server) tryMusicCover(r *http.Request, title *frontend.Title, element string, width int, write func([]byte, string, error) bool) bool {
	ctx := r.Context()
	pr := FromContext(ctx)
	art := s.getHost().Artwork
	req := frontend.ArtworkRequest{Viewer: pr.User, Device: plexDevice(pr), Item: title.Key, PluginNetwork: true}
	if art != nil {
		if images, _, err := art.List(ctx, req); err == nil {
			kinds := []string{frontend.ImagePoster, frontend.ImageThumb, frontend.ImageStill, frontend.ImageBackdrop}
			if element == "thumb" && title.Type == frontend.TypeEpisode {
				kinds[0], kinds[1] = kinds[1], kinds[0]
			}
			if title.PosterPath == "" && title.StillPath == "" && title.BackdropPath != "" {
				kinds = []string{frontend.ImageBackdrop, frontend.ImageThumb, frontend.ImageStill, frontend.ImagePoster}
			}
			for _, kind := range kinds {
				for _, img := range images {
					if img.Kind == kind && img.Path != "" && ctx.Err() == nil &&
						write(art.Read(ctx, req, img, frontend.ArtworkTransform{Width: width})) {
						return true
					}
				}
			}
		}
	}
	// Relative provider paths can have a usable original when the configured
	// size is missing or broken. Hosts without an Artwork service keep their
	// guarded fetcher for the item's own projected external URL.
	path := pluginTitleElementPath(title, element)
	switch {
	case ctx.Err() != nil || path == "":
		return false
	case strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://"):
		if art != nil {
			return write(art.Read(ctx, req, frontend.Image{Kind: frontend.ImagePoster, Path: path}, frontend.ArtworkTransform{Width: width}))
		}
		return s.channelLogos != nil && write(s.channelLogos.GetUntrustedURL(ctx, path))
	default:
		for _, size := range []string{tmdbSize(width), "original"} {
			if img, err := s.svc().images.Get(ctx, s.svc().imageURL(path, size), s.now()); err == nil && img != nil && write(img.Data, img.ContentType, nil) {
				return true
			}
			if size == "original" || ctx.Err() != nil {
				break
			}
		}
		return false
	}
}
