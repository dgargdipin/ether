package plex

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

const artworkChoicePrefix = "ether-choice-"

func artworkChoiceContext(ctx context.Context, kind string) context.Context {
	return frontend.WithArtworkKinds(frontend.WithoutArtworkMetadata(ctx), map[string]bool{kind: true})
}

func ownerArtworkRequest(r *http.Request, key frontend.RatingKey) frontend.ArtworkRequest {
	pr := FromContext(r.Context())
	return frontend.ArtworkRequest{Viewer: pr.User, Item: key, Device: frontend.Device{Product: pr.Product, Platform: pr.Platform}, PluginNetwork: key.IsPluginKey()}
}

func artworkChoiceBase(key frontend.RatingKey, kind string) string {
	element := "thumb"
	if kind == frontend.ImageBackdrop {
		element = "art"
	}
	if kind == frontend.ImageLogo {
		element = "clearLogo"
	}
	return "/library/metadata/" + key.String() + "/" + element
}

func (s *Server) selectOwnerArtwork(w http.ResponseWriter, r *http.Request, req frontend.ArtworkRequest, kind, ref string) {
	art := s.getHost().Artwork
	uploader, ok := art.(frontend.ArtworkUploader)
	ctx := artworkChoiceContext(r.Context(), kind)
	images, _, err := art.List(ctx, req)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	first := true
	for _, img := range images {
		if img.Kind != kind {
			continue
		}
		if ref == artworkChoicePrefix+img.Tag || ref == img.Tag || (first && ref == "") || ref == img.Path {
			if first && (ref == "" || ref == img.Tag) {
				s.writeEmpty(w, r)
				return
			}
			if !ok {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
			data, contentType, err := art.Read(ctx, req, img, frontend.ArtworkTransform{})
			if err == nil && req.Item.IsPluginKey() {
				// Source previews can use a browser format the upload store
				// does not accept, or have a generic upstream content type.
				switch contentType = http.DetectContentType(data); contentType {
				case "image/jpeg", "image/png", "image/webp":
				default:
					data, contentType, err = kitimages.RasterVariant(ctx, nil, data, contentType,
						kitimages.RasterTransform{Fit: true, Normalize: true})
				}
			}
			if err != nil || uploader.Upload(r.Context(), req, kind, data, contentType) != nil {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
			s.writeEmpty(w, r)
			return
		}
		first = false
	}
	if ref == "" {
		s.writeEmpty(w, r)
		return
	}
	writeHTTPError(w, http.StatusBadRequest)
}

const playlistPosterPreviewPrefix = "playlist-poster-"
const playlistDefaultPosterStamp = "playlist-default"

func playlistPosterPath(key frontend.RatingKey, tag string) string {
	return "/library/metadata/" + key.String() + "/thumb/" + playlistPosterPreviewPrefix + tag
}

func (s *Server) handlePosterArtwork(w http.ResponseWriter, r *http.Request) {
	key, err := keyParam(r)
	if err != nil || key.Kind() != frontend.KindPlaylist {
		s.ownerOnly(s.handleOwnerArtwork)(w, r)
		return
	}
	viewer := FromContext(r.Context()).User
	if viewer == nil || viewer.Delegated {
		writeHTTPError(w, http.StatusForbidden)
		return
	}
	req := frontend.ArtworkRequest{Viewer: viewer, Item: key}
	art := s.getHost().Artwork
	if selected := r.URL.Query().Get("url"); r.Method == http.MethodPut && selected != "" {
		base := "/library/metadata/" + key.String() + "/thumb"
		path, _, _ := strings.Cut(selected, "?")
		tag, candidate := strings.CutPrefix(path, base+"/"+playlistPosterPreviewPrefix)
		switch {
		case candidate, selected == "default://", path == base+"/"+playlistDefaultPosterStamp:
			store, ok := art.(frontend.PlaylistPosterArtwork)
			if !ok {
				s.handlePlaylistMetadataRefusal(w, r)
				return
			}
			if candidate && tag == "" {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
			if !candidate {
				tag = ""
			}
			if err := store.SelectPlaylistPoster(r.Context(), req, tag); err != nil {
				s.writeErr(w, r, err)
				return
			}
			s.writeEmpty(w, r)
			return
		}
		// Selection URLs issued by this server are handled above. External
		// image URLs use the same checked fetch as the upload endpoint.
		u, err := url.Parse(selected)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			writeHTTPError(w, http.StatusBadRequest)
			return
		}
	}
	uploader, ok := art.(frontend.ArtworkUploadHandler)
	if !ok {
		s.handlePlaylistMetadataRefusal(w, r)
		return
	}
	if err := uploader.UploadRequest(w, r, req, frontend.ImagePoster, false); err != nil {
		if errors.Is(err, frontend.ErrNotFound) {
			writeHTTPError(w, http.StatusNotFound)
		} else {
			writeHTTPError(w, http.StatusBadRequest)
		}
		return
	}
	s.writeEmpty(w, r)
}

func (s *Server) handleOwnerArtwork(w http.ResponseWriter, r *http.Request) {
	if FromContext(r.Context()).User.Delegated {
		writeHTTPError(w, http.StatusForbidden)
		return
	}
	key, err := keyParam(r)
	if err == nil && key.Kind() == frontend.KindPlaylist {
		s.handlePlaylistMetadataRefusal(w, r)
		return
	}
	uploader, ok := s.getHost().Artwork.(frontend.ArtworkUploadHandler)
	kind := frontend.ImagePoster
	leaf := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	if leaf == "art" || leaf == "arts" {
		kind = frontend.ImageBackdrop
	} else if leaf == "clearLogo" || leaf == "clearLogos" || leaf == "logo" {
		kind = frontend.ImageLogo
	} else if leaf != "poster" && leaf != "posters" {
		writeHTTPError(w, 400)
		return
	} else if key.Kind() == frontend.KindEpisode {
		kind = frontend.ImageStill
	}
	if err != nil || !ok {
		writeHTTPError(w, 404)
		return
	}
	req := ownerArtworkRequest(r, key)
	if selectedURL := r.URL.Query().Get("url"); selectedURL != "" {
		base := artworkChoiceBase(key, kind)
		if parsed, err := url.Parse(selectedURL); err == nil && parsed.User == nil {
			local := parsed.Scheme == "" && parsed.Host == ""
			if key.IsPluginKey() && parsed.Path == "/photo/:/transcode" &&
				(local || (parsed.Scheme == "http" || parsed.Scheme == "https") && s.isSelfHost(r, parsed.Scheme, parsed.Host)) {
				// The picker can send back the preview's transcode URL.
				// Resolve its candidate on this item without fetching the URL.
				inner, err := url.Parse(photoQueryValue(parsed.Query(), "url"))
				if err == nil && inner.User == nil &&
					(inner.Scheme == "" && inner.Host == "" || inner.Scheme == "http" || inner.Scheme == "https") {
					if ref, ok := strings.CutPrefix(inner.Path, base+"/"+artworkChoicePrefix); ok && ref != "" {
						s.selectOwnerArtwork(w, r, req, kind, artworkChoicePrefix+ref)
						return
					}
				}
			}
			if local || (parsed.Scheme == "http" || parsed.Scheme == "https") &&
				(strings.EqualFold(parsed.Host, r.Host) || key.IsPluginKey() && s.isSelfHost(r, parsed.Scheme, parsed.Host)) {
				if parsed.Path == base {
					s.selectOwnerArtwork(w, r, req, kind, "")
					return
				}
				if ref, ok := strings.CutPrefix(parsed.Path, base+"/"); ok {
					s.selectOwnerArtwork(w, r, req, kind, ref)
					return
				}
				if local {
					s.selectOwnerArtwork(w, r, req, kind, selectedURL)
					return
				}
			}
		}
	}
	if err := uploader.UploadRequest(w, r, req, kind, false); err != nil {
		writeHTTPError(w, 400)
		return
	}
	s.writeEmpty(w, r)
}

func (s *Server) ownerArtworkCandidates(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/posters") && !strings.HasSuffix(r.URL.Path, "/arts") && !strings.HasSuffix(r.URL.Path, "/clearLogos") {
		writeHTTPError(w, 404)
		return
	}
	key, err := keyParam(r)
	art := s.getHost().Artwork
	if err != nil || art == nil {
		writeHTTPError(w, 404)
		return
	}
	kind := frontend.ImagePoster
	switch {
	case strings.HasSuffix(r.URL.Path, "/arts"):
		kind = frontend.ImageBackdrop
	case strings.HasSuffix(r.URL.Path, "/clearLogos"):
		kind = frontend.ImageLogo
	case key.Kind() == frontend.KindEpisode:
		kind = frontend.ImageStill
	}
	req := ownerArtworkRequest(r, key)
	images, _, err := art.List(artworkChoiceContext(r.Context(), kind), req)
	if err != nil {
		writeHTTPError(w, 404)
		return
	}
	mc := libraryContainer()
	for _, img := range images {
		if img.Kind != kind {
			continue
		}
		selected := len(mc.Metadata) == 0
		path := artworkChoiceBase(key, kind) + "/" + artworkChoicePrefix + img.Tag
		candidate := model.Metadata{RatingKey: path, Key: path, Thumb: path, Extra: []model.Attr{model.A("selected", selected)}}
		candidate.SetElement("Photo")
		mc.Metadata = append(mc.Metadata, candidate)
		if req.Viewer == nil || !req.Viewer.IsOwner || req.Viewer.Delegated {
			break
		}
	}
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

func (s *Server) serveArtworkChoice(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, element, tag string) {
	kind := frontend.ImagePoster
	switch {
	case element == "art":
		kind = frontend.ImageBackdrop
	case element == "clearLogo":
		kind = frontend.ImageLogo
	case key.Kind() == frontend.KindEpisode:
		kind = frontend.ImageStill
	}
	art := s.getHost().Artwork
	req := ownerArtworkRequest(r, key)
	ctx := artworkChoiceContext(r.Context(), kind)
	if art != nil {
		images, _, err := art.List(ctx, req)
		if err == nil {
			for _, img := range images {
				if img.Kind != kind || img.Tag != tag {
					continue
				}
				data, ct, err := art.Read(ctx, req, img, frontend.ArtworkTransform{})
				if err == nil {
					data, ct, err = s.transformPhoto(r, data, ct)
				}
				if err == nil {
					w.Header().Add("Vary", "X-Plex-Token")
					writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
					return
				}
				break
			}
		}
	}
	writeHTTPError(w, http.StatusNotFound)
}

func (s *Server) ownerArtworkVersion(t *frontend.Title, kind string) string {
	return s.ownerArtworkVersionContext(context.Background(), t, kind)
}

func (s *Server) withOwnerArtworkPage(ctx context.Context, titles []frontend.Title) context.Context {
	if versions, ok := s.getHost().Artwork.(frontend.OwnerArtworkPageVersioner); ok {
		return versions.WithOwnerArtworkPage(ctx, titles)
	}
	return ctx
}

func (s *Server) ownerArtworkVersionContext(ctx context.Context, t *frontend.Title, kind string) string {
	if s != nil {
		if versions, ok := s.getHost().Artwork.(frontend.OwnerArtworkPageVersioner); ok {
			return versions.OwnerArtworkVersionContext(ctx, t, kind)
		}
		if versions, ok := s.getHost().Artwork.(frontend.OwnerArtworkVersioner); ok {
			return versions.OwnerArtworkVersion(t, kind)
		}
	}
	return ""
}
