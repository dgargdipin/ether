package plex

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

// serveWideCardArtwork serves Wide shelf and Hero artwork through the shared
// artwork service (existing viewer-language titled landscape art first, then
// server-composited backdrop + clearLogo, then clean typography fallback).
// A false return lets serveItemImage fall back to the ordinary clean backdrop.
func (s *Server) serveWideCardArtwork(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, requestedWidth int) bool {
	if key.Kind() != frontend.KindMovie && key.Kind() != frontend.KindShow {
		return false
	}
	if requestedWidth > 4000 {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	art := s.getHost().Artwork
	discovery := s.discovery()
	if art == nil || discovery == nil || discovery.Overlays == nil {
		return false
	}
	width := min(4000, photoCanvasWidth(r, true))
	if width == 0 {
		width = 960
	}
	ctx := r.Context()
	pr := FromContext(ctx)
	req := frontend.ArtworkRequest{
		Viewer: pr.User,
		Item:   key,
		Device: frontend.Device{Language: pr.Language, Product: pr.Product, Platform: pr.Platform},
	}
	images, complete, err := art.List(ctx, req)
	if err != nil || !complete {
		return false
	}
	var backdropImg frontend.Image
	for _, img := range images {
		if img.Kind == frontend.ImageBackdrop {
			backdropImg = img
			break
		}
	}
	if backdropImg.Path == "" {
		return false
	}
	data, ct, err := art.Read(ctx, req, frontend.WideCardArtwork(backdropImg), frontend.ArtworkTransform{Width: width})
	if err != nil || len(data) == 0 {
		return false
	}
	data, ct, err = s.transformPhoto(r, data, ct)
	if err != nil || len(data) == 0 {
		return false
	}
	w.Header().Add("Vary", "X-Plex-Product, X-Plex-Platform, X-Plex-Token, X-Plex-Language, X-Plex-Accept-Language, Accept-Language")
	writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
	return true
}
