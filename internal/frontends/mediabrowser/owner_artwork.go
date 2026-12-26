package mediabrowser

import (
	"errors"
	"github.com/braedonsaunders/ether/internal/frontend"
	"net/http"
	"strings"
)

func (i *instance) uploadImage(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil || !v.IsOwner || v.Delegated {
		http.Error(w, "Forbidden", 403)
		return
	}
	key, err := i.resolveItemKey(r, v, r.PathValue("itemId"))
	uploader, ok := i.host.Artwork.(frontend.ArtworkUploadHandler)
	if err != nil || !ok {
		http.NotFound(w, r)
		return
	}
	kind := frontend.ImagePoster
	switch strings.ToLower(r.PathValue("imageType")) {
	case "primary":
		if key.Kind() == frontend.KindEpisode {
			kind = frontend.ImageStill
		}
	case "backdrop":
		kind = frontend.ImageBackdrop
	case "logo":
		kind = frontend.ImageLogo
	case "thumb":
		if key.Kind() != frontend.KindEpisode {
			http.Error(w, "Unsupported image type", 400)
			return
		}
		kind = frontend.ImageStill
	default:
		http.Error(w, "Unsupported image type", 400)
		return
	}
	if err := uploader.UploadRequest(w, r, frontend.ArtworkRequest{Viewer: v, Item: key, Device: device(r)}, kind, true); err != nil {
		if errors.Is(err, frontend.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "Invalid image", 400)
		return
	}
	w.WriteHeader(204)
}
