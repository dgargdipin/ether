package admin

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediux"
)

type MediUXQuery struct {
	Target                    core.RatingKey
	Creator, Language, Search string
	Sort, Cursor              string
}

type MediUXPreviewRequest struct {
	Target string      `json:"targetKey"`
	Input  string      `json:"input"`
	Type   mediux.Kind `json:"setType"`
}

type MediUXApplyRequest struct {
	PreviewID         string   `json:"previewId"`
	AssetIDs          []string `json:"assetIds"`
	AutoSync          bool     `json:"autoSync"`
	SkipTitleOverlays bool     `json:"skipTitleOverlays"`
}

type MediUXUpdateRequest struct {
	AutoSync          *bool `json:"autoSync"`
	SkipTitleOverlays *bool `json:"skipTitleOverlays"`
}

type MediUXRevertRequest struct {
	AssetIDs []string `json:"assetIds"`
}

type MediUXThumbnail struct {
	ImageURL        string         `json:"imageUrl"`
	PlaceholderURL  string         `json:"placeholderUrl"`
	CreatorUsername string         `json:"creatorUsername,omitempty"`
	ArtworkID       string         `json:"artworkId,omitempty"`
	Counts          map[string]int `json:"counts,omitempty"`
}

// MediUXService binds owner console operations to the shared artwork store.
type MediUXService interface {
	// BeginRemote admits public MediUX work and ties it to the integration setting.
	// Call the returned cleanup function after the work finishes.
	BeginRemote(context.Context) (context.Context, func(), error)
	List(context.Context, int64, MediUXQuery) (any, error)
	Preview(context.Context, int64, MediUXPreviewRequest) (any, error)
	Apply(context.Context, int64, MediUXApplyRequest) (any, error)
	Applications(context.Context, int64, core.RatingKey) (any, error)
	Update(context.Context, int64, string, MediUXUpdateRequest) (any, error)
	Revert(context.Context, int64, string, []string) (any, error)
	Sync(context.Context, int64, string) (any, error)
	Image(context.Context, int64, string, string, string) ([]byte, string, error)
	Thumbnail(context.Context, mediux.Ref, mediux.AssetKind) ([]byte, string, error)
	DescribeThumbnail(context.Context, int64, mediux.Ref, mediux.AssetKind) (MediUXThumbnail, error)
	ThumbnailRendition(context.Context, int64, mediux.Ref, mediux.AssetKind, string, string) ([]byte, string, error)
}

type MediUXHTTPError struct {
	Status        int
	Code, Message string
	Details       any
}

func (e MediUXHTTPError) Error() string { return e.Message }

var ErrMediUXDisabled = errors.New("MediUX is turned off in Integrations.")

func (h *Handler) mediuxRoutes(api func(string, http.HandlerFunc)) {
	if h.deps.MediUX == nil {
		return
	}
	s := h.deps.MediUX
	owner := func(handler func(http.ResponseWriter, *http.Request, int64) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			access, ok := RequestAccess(r.Context())
			if !ok || !access.Owner || access.OwnerID <= 0 || access.OwnerAPIScope != "" {
				writeError(w, http.StatusForbidden, "forbidden", "Owner access is required")
				return
			}
			if err := handler(w, r, access.OwnerID); err != nil {
				h.writeMediUXError(w, err)
			}
		}
	}
	remote := func(handler func(http.ResponseWriter, *http.Request, int64) error) http.HandlerFunc {
		return owner(func(w http.ResponseWriter, r *http.Request, id int64) error {
			ctx, finish, err := s.BeginRemote(r.Context())
			if err != nil {
				return err
			}
			defer finish()
			err = handler(w, r.WithContext(ctx), id)
			if err != nil && errors.Is(context.Cause(ctx), ErrMediUXDisabled) {
				return ErrMediUXDisabled
			}
			return err
		})
	}
	if libraries, ok := s.(mediuxLibraryService); ok {
		mediuxLibraryRoutes(api, libraries, owner, remote)
	}
	api("GET /api/artwork/mediux/sets", remote(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		q := r.URL.Query()
		target, err := core.ParseRatingKey(q.Get("targetKey"))
		if err != nil {
			return mediux.ErrInput
		}
		result, err := s.List(r.Context(), owner, MediUXQuery{Target: target, Creator: q.Get("creator"), Language: q.Get("language"), Search: q.Get("q"), Sort: q.Get("sort"), Cursor: q.Get("cursor")})
		return mediuxJSON(w, result, err)
	}))
	api("POST /api/artwork/mediux/preview", remote(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		var body MediUXPreviewRequest
		if err := mediuxDecode(w, r, &body, 2<<20); err != nil {
			return err
		}
		result, err := s.Preview(r.Context(), owner, body)
		return mediuxJSON(w, result, err)
	}))
	api("POST /api/artwork/mediux/apply", remote(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		var body MediUXApplyRequest
		if err := mediuxDecode(w, r, &body, 512<<10); err != nil {
			return err
		}
		result, err := s.Apply(r.Context(), owner, body)
		return mediuxJSON(w, result, err)
	}))
	api("GET /api/artwork/mediux/applications", owner(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		var target core.RatingKey
		if raw := r.URL.Query().Get("targetKey"); raw != "" {
			var err error
			target, err = core.ParseRatingKey(raw)
			if err != nil {
				return mediux.ErrInput
			}
		}
		res, err := s.Applications(r.Context(), owner, target)
		return mediuxJSON(w, res, err)
	}))
	api("PATCH /api/artwork/mediux/applications/{id}", owner(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		var body MediUXUpdateRequest
		if err := mediuxDecode(w, r, &body, 4096); err != nil {
			return err
		}
		res, err := s.Update(r.Context(), owner, r.PathValue("id"), body)
		return mediuxJSON(w, res, err)
	}))
	api("DELETE /api/artwork/mediux/applications/{id}", owner(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		res, err := s.Revert(r.Context(), owner, r.PathValue("id"), nil)
		return mediuxJSON(w, res, err)
	}))
	api("POST /api/artwork/mediux/applications/{id}/revert", owner(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		var body MediUXRevertRequest
		if !EmptyRequestBody(r) {
			if err := mediuxDecode(w, r, &body, 512<<10); err != nil {
				return err
			}
		}
		res, err := s.Revert(r.Context(), owner, r.PathValue("id"), body.AssetIDs)
		return mediuxJSON(w, res, err)
	}))
	api("POST /api/artwork/mediux/applications/{id}/sync", remote(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		res, err := s.Sync(r.Context(), owner, r.PathValue("id"))
		return mediuxJSON(w, res, err)
	}))
	api("GET /api/artwork/mediux/previews/{preview}/images/{asset}", remote(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		data, ct, err := s.Image(r.Context(), owner, r.PathValue("preview"), r.PathValue("asset"), r.URL.Query().Get("size"))
		return mediuxImage(w, data, ct, err)
	}))
	api("GET /api/artwork/mediux/thumbnails/{kind}/{id}", remote(func(w http.ResponseWriter, r *http.Request, owner int64) error {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return mediux.ErrInput
		}
		ref := mediux.Ref{Kind: mediux.Kind(r.PathValue("kind")), ID: id}
		query := r.URL.Query()
		kind := mediux.AssetKind(query.Get("kind"))
		if grant := query.Get("rendition"); grant != "" {
			data, ct, err := s.ThumbnailRendition(r.Context(), owner, ref, kind, grant, query.Get("size"))
			return mediuxImage(w, data, ct, err)
		}
		if query.Get("describe") == "1" {
			thumb, err := s.DescribeThumbnail(r.Context(), owner, ref, kind)
			w.Header().Set("Cache-Control", "private, no-store")
			return mediuxJSON(w, thumb, err)
		}
		data, ct, err := s.Thumbnail(r.Context(), ref, kind)
		return mediuxImage(w, data, ct, err)
	}))
}

func mediuxDecode(w http.ResponseWriter, r *http.Request, dst any, limit int64) error {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(dst); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return mediux.ErrLimit
		}
		return mediux.ErrInput
	}
	return nil
}

func mediuxJSON(w http.ResponseWriter, result any, err error) error {
	if err == nil {
		writeJSON(w, http.StatusOK, result)
	}
	return err
}

func mediuxImage(w http.ResponseWriter, data []byte, contentType string, err error) error {
	if err != nil {
		return err
	}
	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch mediaType {
	case "image/jpeg", "image/png", "image/webp", "image/avif":
	default:
		return mediux.ErrImage
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
	return nil
}

func (h *Handler) writeMediUXError(w http.ResponseWriter, err error) {
	var detail MediUXHTTPError
	var ambiguous mediux.AmbiguousError
	switch {
	case errors.As(err, &detail):
	case errors.Is(err, ErrMediUXDisabled):
		detail = MediUXHTTPError{http.StatusConflict, "disabled", ErrMediUXDisabled.Error(), nil}
	case errors.As(err, &ambiguous):
		detail = MediUXHTTPError{409, "ambiguous_input", "Choose the type of MediUX set to open.", map[string]any{"setTypes": ambiguous.Types}}
	case errors.Is(err, mediux.ErrInput), errors.Is(err, core.ErrUnsupported):
		detail = MediUXHTTPError{400, "invalid_input", "Choose a MediUX set or paste a supported MediUX link or YAML export.", nil}
	case errors.Is(err, mediux.ErrNotFound), errors.Is(err, core.ErrNotFound):
		detail = MediUXHTTPError{404, "not_found", "This artwork or library item could not be found.", nil}
	case errors.Is(err, mediux.ErrLimit):
		detail = MediUXHTTPError{413, "limit_exceeded", "This import is too large. Try one set or fewer images.", nil}
	case errors.Is(err, mediux.ErrImage):
		detail = MediUXHTTPError{422, "unsupported_image", "This image could not be used.", nil}
	case errors.Is(err, mediux.ErrUnavailable), errors.Is(err, core.ErrNotAvailable):
		detail = MediUXHTTPError{503, "upstream_unavailable", "MediUX artwork is unavailable right now. Try again shortly.", nil}
	default:
		h.writeServiceError(w, err)
		return
	}
	failure := map[string]any{"code": detail.Code, "message": detail.Message}
	if detail.Details != nil {
		failure["details"] = detail.Details
	}
	writeJSON(w, detail.Status, map[string]any{"error": failure})
}
