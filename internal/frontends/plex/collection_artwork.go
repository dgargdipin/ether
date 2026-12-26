package plex

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

// CollectionArtworker is optionally implemented by Deps.Collections to
// serve generated collection posters (internal/collections renders them
// with internal/artwork). ok=false falls back to the TMDB artwork path.
type CollectionArtworker interface {
	CollectionArtwork(ctx context.Context, user *frontend.Viewer, key frontend.RatingKey, element string, width int) (data []byte, contentType string, ok bool, err error)
}

// serveCollectionArtwork answers an image request for a collection with
// its generated poster, reporting whether it did.
func (s *Server) serveCollectionArtwork(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, element string, width int) bool {
	if key.Kind() != frontend.KindSmart {
		return false
	}
	art, ok := s.collections().(CollectionArtworker)
	if !ok {
		return false
	}
	// Same visibility as the collection itself; on failure the TMDB path
	// below answers (404 for a collection the viewer may not see).
	if _, err := s.collection(r.Context(), FromContext(r.Context()).User, key); err != nil {
		return false
	}
	if width == 0 {
		_, height := photoDimensions(r)
		if height > 0 {
			width = photoCanvasWidth(r, element == "art" || element == "background")
		} else if pr := FromContext(r.Context()); frontend.ClassifyDevice(pr.Product, pr.Platform, pr.Device) == "tv" {
			width = unsizedImageWidth(r, element, 0)
		}
	}
	data, ct, ok, err := art.CollectionArtwork(r.Context(), FromContext(r.Context()).User, key, element, width)
	if err != nil || !ok || len(data) == 0 {
		return false
	}
	data, ct, err = s.transformPhoto(r, data, ct)
	if err != nil {
		writeHTTPError(w, http.StatusBadGateway)
		return true
	}
	h := w.Header()
	h.Add("Vary", "X-Plex-Product")
	h.Add("Vary", "X-Plex-Token")
	writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
	return true
}

// collectionStamp versions collection artwork URLs so Plex clients refetch
// a poster when the collection changes.
func collectionStamp(c *frontend.Collection) string {
	if c != nil && c.LogoIsWordmark {
		return "wordmark-" + strings.TrimPrefix(c.LogoPath, "/")
	}
	if c != nil && c.Key.IsHomeNetwork() && c.GeneratedPoster {
		return "2"
	}
	if c == nil || c.UpdatedAt.IsZero() {
		return "1"
	}
	return strconv.FormatInt(c.UpdatedAt.Unix(), 10)
}

type collectionOwnerArtwork interface {
	WithOwnerCollectionArtworkPage(context.Context, []frontend.RatingKey) context.Context
	OwnerCollectionArtworkVersion(context.Context, frontend.RatingKey, string) string
}

func (s *Server) withCollectionArtworkPage(ctx context.Context, collections []frontend.Collection) context.Context {
	art, ok := s.getHost().Artwork.(collectionOwnerArtwork)
	if !ok || len(collections) == 0 {
		return ctx
	}
	keys := make([]frontend.RatingKey, 0, len(collections))
	for _, collection := range collections {
		if !collection.Key.IsHomeNetwork() && !collection.Key.IsEphemeral() {
			keys = append(keys, collection.Key)
		}
	}
	return art.WithOwnerCollectionArtworkPage(ctx, keys)
}

func (s *Server) collectionOwnerVersion(ctx context.Context, c *frontend.Collection, kind string) string {
	if art, ok := s.getHost().Artwork.(collectionOwnerArtwork); ok && !c.Key.IsHomeNetwork() && !c.Key.IsEphemeral() {
		return art.OwnerCollectionArtworkVersion(ctx, c.Key, kind)
	}
	return ""
}

func (s *Server) collectionPosterStamp(ctx context.Context, c *frontend.Collection) string {
	if stamp := s.collectionOwnerVersion(ctx, c, frontend.ImagePoster); stamp != "" {
		return stamp
	}
	return collectionStamp(c)
}

func (s *Server) collectionArtworkStamps(ctx context.Context, c *frontend.Collection) (poster, backdrop, logo string) {
	poster = s.collectionPosterStamp(ctx, c)
	backdrop = s.collectionOwnerVersion(ctx, c, frontend.ImageBackdrop)
	if backdrop == "" && c.BackdropPath != "" {
		backdrop = collectionStamp(c)
	}
	logo = s.collectionOwnerVersion(ctx, c, frontend.ImageLogo)
	return poster, backdrop, logo
}
