package admin

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type ownerTitles interface {
	CreateManualTitle(context.Context, catalog.ManualTitleInput, *core.ManualTitleSource) (*core.Title, error)
	EditableTitle(context.Context, core.RatingKey) (*core.Title, error)
	TitleLocks(context.Context, core.RatingKey) ([]string, error)
	EditTitle(context.Context, core.RatingKey, catalog.TitleEdit) error
	OwnerTitlePage(context.Context, bool, core.RatingKey, int) ([]core.Title, error)
	ManualTitleSuggestions(context.Context, core.Title) ([]frontend.TitleMatchCandidate, error)
}

type manualArtwork interface {
	UploadManualArtwork(http.ResponseWriter, *http.Request, *core.Viewer, core.RatingKey, string) error
	OwnerArtwork(context.Context, frontend.ArtworkRequest, string) ([]byte, string, error)
}

func (h *Handler) manualTitleRoutes(api func(string, http.HandlerFunc)) {
	api("POST /api/metadata/manual-titles", withAuditOperation(auditlog.ConsoleMutation, h.handleOwnerTitles))
	api("POST /api/metadata/manual-titles/link-preview", withAuditOperation(auditlog.ConsolePreview, h.handleManualTitleLink))
	api("GET /api/metadata/manual-titles", h.handleOwnerTitles)
	api("GET /api/metadata/manual-nfo", h.handleManualNFO)
	api("POST /api/metadata/manual-episodes/preview", withAuditOperation(auditlog.ConsolePreview, h.handleManualEpisodePreview))
	// Paging advances the directory handle stored for the cursor.
	api("POST /api/metadata/manual-files", h.handleManualFiles)
	api("GET /api/metadata/manual-files/matches", h.handleManualFileMatch)
	api("PUT /api/metadata/manual-files/match", h.handleManualFileMatch)
	api("GET /api/catalog/title/{key}/manual-hierarchy", h.handleManualHierarchy)
	api("GET /api/catalog/title/{key}/edits", h.handleTitleEdits)
	api("PATCH /api/catalog/title/{key}/edits", h.handleTitleEdits)
	api("GET /api/catalog/title/{key}/manual-artwork/{kind}", h.handleManualArtwork)
	api("POST /api/catalog/title/{key}/manual-artwork/{kind}", h.handleManualArtwork)
	api("DELETE /api/catalog/title/{key}/manual-artwork/{kind}", h.handleManualArtwork)
}

func (h *Handler) ownerTitles(w http.ResponseWriter, r *http.Request) (ownerTitles, bool) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner {
		writeError(w, http.StatusForbidden, "owner_required", http.StatusText(http.StatusForbidden))
		return nil, false
	}
	svc, ok := h.deps.TitleManagement.(ownerTitles)
	if !ok {
		writeTitleManagementError(w, core.ErrNotAvailable)
	}
	return svc, ok
}

type ownerTitleCard struct {
	TitleCard
	Locked []string         `json:"locked,omitempty"`
	Match  *ownerTitleMatch `json:"match,omitempty"`
}

type ownerTitleMatch struct {
	TitleCard
	Source     core.MetadataSourceID `json:"source"`
	ProviderID string                `json:"providerId"`
}

func (h *Handler) handleOwnerTitles(w http.ResponseWriter, r *http.Request) {
	svc, ok := h.ownerTitles(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodPost {
		var body struct {
			catalog.ManualTitleInput
			Source *core.ManualTitleSource `json:"source"`
		}
		if decodeJSON(r, &body) != nil {
			writeTitleManagementError(w, core.ErrUnsupported)
			return
		}
		title, err := svc.CreateManualTitle(ctx, body.ManualTitleInput, body.Source)
		if err != nil {
			writeTitleManagementError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, CardFor(*title))
		return
	}
	q := r.URL.Query()
	after := core.RatingKey(0)
	if raw := q.Get("after"); raw != "" {
		var err error
		after, err = core.ParseRatingKey(raw)
		if err != nil {
			writeTitleManagementError(w, core.ErrUnsupported)
			return
		}
	}
	mode := q.Get("list")
	limit := 24
	if mode == "suggestions" {
		limit = 3
	}
	titles, err := svc.OwnerTitlePage(ctx, mode == "edited", after, limit)
	if err != nil {
		writeTitleManagementError(w, err)
		return
	}
	result := struct {
		Items []ownerTitleCard `json:"items"`
		Next  string           `json:"next,omitempty"`
	}{Items: make([]ownerTitleCard, 0, len(titles))}
	if mode == "suggestions" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
	}
	for _, title := range titles {
		card := ownerTitleCard{TitleCard: CardFor(title)}
		if mode == "edited" {
			card.Locked, err = svc.TitleLocks(ctx, title.Key)
			if err != nil {
				writeTitleManagementError(w, err)
				return
			}
		}
		if mode == "suggestions" {
			matches, err := svc.ManualTitleSuggestions(ctx, title)
			if err == nil && len(matches) == 1 {
				hit := matches[0]
				card.Match = &ownerTitleMatch{TitleCard: CardFor(hit.Title), Source: hit.Ref.Source, ProviderID: hit.Ref.ID}
			}
			if card.Match == nil {
				continue
			}
		}
		result.Items = append(result.Items, card)
	}
	if len(titles) == limit {
		result.Next = titles[len(titles)-1].Key.String()
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) handleTitleEdits(w http.ResponseWriter, r *http.Request) {
	svc, ok := h.ownerTitles(w, r)
	if !ok {
		return
	}
	key, err := core.ParseRatingKey(r.PathValue("key"))
	if err != nil || key.Kind() != core.KindMovie && key.Kind() != core.KindShow && key.Kind() != core.KindEpisode {
		writeTitleManagementError(w, core.ErrNotFound)
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodPatch {
		var edit catalog.TitleEdit
		if decodeJSON(r, &edit) != nil {
			writeTitleManagementError(w, core.ErrUnsupported)
			return
		}
		if err := svc.EditTitle(ctx, key, edit); err != nil {
			writeTitleManagementError(w, err)
			return
		}
	}
	title, err := svc.EditableTitle(ctx, key)
	if err != nil {
		writeTitleManagementError(w, err)
		return
	}
	fields, err := svc.TitleLocks(ctx, title.Key)
	if err != nil {
		writeTitleManagementError(w, err)
		return
	}
	date := ""
	released := title.Released
	if !title.EpisodeAirDate.IsZero() {
		released = title.EpisodeAirDate
	}
	if !released.IsZero() {
		date = released.Format(time.DateOnly)
	}
	genres := title.Genres
	if genres == nil {
		genres = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"locked": fields, "manualType": title.ManualType, "type": title.Type,
		"fields": map[string]any{
			"title": title.Title, "originalTitle": title.OriginalTitle, "summary": title.Summary,
			"year": title.Year, "season": title.Season, "episode": title.Episode, "releaseDate": date, "runtimeMinutes": int(title.Runtime / time.Minute),
			"language": title.Language, "contentRating": title.ContentRating, "genres": genres, "searchTerms": title.ManualSearch,
		},
	})
}

func (h *Handler) handleManualArtwork(w http.ResponseWriter, r *http.Request) {
	svc, ok := h.ownerTitles(w, r)
	if !ok {
		return
	}
	a, ok := h.deps.OwnerArtwork.(manualArtwork)
	key, err := core.ParseRatingKey(r.PathValue("key"))
	kind := r.PathValue("kind")
	if !ok || err != nil || kind != frontend.ImagePoster && kind != frontend.ImageBackdrop && kind != frontend.ImageLogo && kind != frontend.ImageStill {
		writeTitleManagementError(w, core.ErrNotFound)
		return
	}
	if key.Kind() != core.KindCollection && key.Kind() != core.KindSmart {
		title, err := svc.EditableTitle(r.Context(), key)
		if err != nil || title == nil || title.Key != key || kind == frontend.ImageStill && title.Type != core.TypeEpisode {
			writeTitleManagementError(w, core.ErrNotFound)
			return
		}
	}
	access, _ := RequestAccess(r.Context())
	viewer := &core.Viewer{ID: access.OwnerID, IsOwner: true}
	if r.Method == http.MethodPost {
		if err := a.UploadManualArtwork(w, r, viewer, key, kind); err != nil {
			writeTitleManagementError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method == http.MethodDelete {
		clearer, ok := a.(interface {
			ClearManualArtwork(context.Context, *core.Viewer, core.RatingKey, string) error
		})
		if !ok {
			writeTitleManagementError(w, core.ErrNotAvailable)
			return
		}
		if err := clearer.ClearManualArtwork(r.Context(), viewer, key, kind); err != nil {
			writeTitleManagementError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	data, ct, err := a.OwnerArtwork(r.Context(), frontend.ArtworkRequest{Item: key, Viewer: viewer}, kind)
	if err != nil {
		writeTitleManagementError(w, err)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if source, ok := a.(interface {
		MediuxAttribution(context.Context, *core.Title, string, []byte) *artwork.MediuxAttribution
	}); ok {
		if credit := source.MediuxAttribution(r.Context(), &core.Title{Key: key}, kind, data); credit != nil {
			if credit.Revision != "" {
				w.Header().Set("X-Ether-Mediux-Artwork", "1")
			}
			if credit.CreatorURL != "" {
				// Credits with a profile URL have a validated ASCII username.
				w.Header().Set("X-Ether-Mediux-Creator", credit.CreatorUsername)
				w.Header().Set("X-Ether-Mediux-Creator-URL", credit.CreatorURL)
			}
		}
	}
	_, _ = w.Write(data)
}

func manualArtworkUpload(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/catalog/title/")
	if !ok {
		return false
	}
	key, kind, ok := strings.Cut(rest, "/manual-artwork/")
	if !ok || strings.Contains(key, "/") {
		return false
	}
	return kind == frontend.ImagePoster || kind == frontend.ImageBackdrop || kind == frontend.ImageLogo || kind == frontend.ImageStill
}

func (h *Handler) handleManualFiles(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.ownerTitles(w, r); !ok {
		return
	}
	svc, ok := h.deps.TitleManagement.(interface {
		ManualFolders(context.Context) ([]core.ManualFolder, error)
		ManualFiles(context.Context, string, string, string, string) (core.ManualFilePage, error)
	})
	if !ok {
		writeTitleManagementError(w, core.ErrNotAvailable)
		return
	}
	q := r.URL.Query()
	if q.Get("plugin") == "" {
		folders, err := svc.ManualFolders(r.Context())
		if err != nil {
			writeTitleManagementError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, folders)
		return
	}
	page, err := svc.ManualFiles(r.Context(), q.Get("plugin"), q.Get("root"), q.Get("path"), q.Get("cursor"))
	if err != nil {
		writeTitleManagementError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (h *Handler) handleManualFileMatch(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.ownerTitles(w, r); !ok {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		q := r.URL.Query()
		year, _ := strconv.Atoi(q.Get("year"))
		matches, err := h.deps.TitleManagement.SearchMetadataMatches(ctx, core.MetadataSourceID(q.Get("source")), core.MetadataSearch{Title: q.Get("q"), Year: year, Type: core.TypeMovie})
		if err != nil {
			writeTitleManagementError(w, err)
			return
		}
		out := make([]ownerTitleMatch, 0, len(matches))
		for _, match := range matches {
			out = append(out, ownerTitleMatch{TitleCard: CardFor(match.Title), Source: match.Ref.Source, ProviderID: match.Ref.ID})
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	attach, ok := h.deps.TitleManagement.(interface {
		AttachFileMatch(context.Context, core.ProviderRef, core.ManualTitleSource) (core.RatingKey, error)
	})
	if !ok {
		writeTitleManagementError(w, core.ErrNotAvailable)
		return
	}
	var body struct {
		Source     core.MetadataSourceID       `json:"source"`
		ProviderID string                      `json:"providerId"`
		File       core.ManualTitleSource      `json:"file"`
		Type       core.MediaType              `json:"type"`
		Seasons    []catalog.ManualSeasonInput `json:"seasons"`
	}
	if decodeJSON(r, &body) != nil {
		writeTitleManagementError(w, core.ErrUnsupported)
		return
	}
	ref := core.ProviderRef{Source: body.Source, ID: strings.TrimSpace(body.ProviderID), Type: core.TypeMovie}
	var key core.RatingKey
	var err error
	if body.Type == core.TypeShow {
		ref.Type = body.Type
		shows, ok := h.deps.TitleManagement.(interface {
			AttachManualShowMatch(context.Context, core.ProviderRef, []catalog.ManualSeasonInput) (core.RatingKey, error)
		})
		if !ok {
			writeTitleManagementError(w, core.ErrNotAvailable)
			return
		}
		key, err = shows.AttachManualShowMatch(ctx, ref, body.Seasons)
	} else {
		key, err = attach.AttachFileMatch(ctx, ref, body.File)
	}
	if err != nil {
		writeTitleManagementError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"key": key.String()})
}
