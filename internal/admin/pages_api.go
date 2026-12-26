package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/personalize"
)

// Recommendations pages owner API (design §7). Every route is owner-only.
//
// Page keys in URLs: a key's "/" is written as "~", so "library:12/recommended"
// is /api/pages/library:12~recommended (":" is a legal path character; a
// client that percent-encodes it as %3A works too). Tab keys never contain
// "~", so the mapping is exact both ways. Home is /api/pages/home.

// RecommendationPages is the engine behind /api/pages (internal/personalize.Engine).
type RecommendationPages interface {
	Pages(ctx context.Context) []core.RowPage
	Page(ctx context.Context, key core.PageKey) (core.RowPage, bool)
	PageDocument(ctx context.Context, key core.PageKey) (core.PageDocument, error)
	// SavePage returns personalize.ErrPageConflict when the revision is
	// stale and *personalize.ValidationError for an invalid page.
	SavePage(ctx context.Context, p core.RowPage) (core.RowPage, error)
	ResetPage(ctx context.Context, key core.PageKey) error
	PageSources(ctx context.Context, key core.PageKey) (core.PageSources, error)
	// PreviewPage, PreviewPageRow and PageImpact take a nil viewer for the
	// typical viewer.
	PreviewPage(ctx context.Context, viewer *core.User, key core.PageKey, req core.PagePreviewRequest) (*core.PagePreview, error)
	PreviewPageRow(ctx context.Context, viewer *core.User, key core.PageKey, req core.RowPreviewRequest) (*core.RowPreview, error)
	PageImpact(ctx context.Context, key core.PageKey, draft core.RowPage) (core.PageImpact, error)
	CollectionUsage(ctx context.Context, collectionID string, pageName func(core.PageKey) string) []core.PageUsage
	WithCollectionPageCleanup(ctx context.Context, remove func() error) error
}

// PageKeyPath is the URL form of a page key ("/" → "~").
func PageKeyPath(k core.PageKey) string { return strings.ReplaceAll(string(k), "/", "~") }

func pageKeyFromPath(s string) core.PageKey { return core.PageKey(strings.ReplaceAll(s, "~", "/")) }

func (h *Handler) pageRoutes(api func(pattern string, fn http.HandlerFunc)) {
	api("GET /api/pages", h.handleListPages)
	api("GET /api/pages/{key}", h.handleGetPage)
	api("PUT /api/pages/{key}", h.handlePutPage)
	api("DELETE /api/pages/{key}", h.handleResetPage)
	api("GET /api/pages/{key}/sources", h.handlePageSources)
	api("GET /api/pages/{key}/template", h.handlePageTemplate)
	api("POST /api/pages/{key}/preview", h.handlePagePreview)
	api("POST /api/pages/{key}/rows/preview", h.handlePageRowPreview)
	api("POST /api/pages/{key}/impact", h.handlePageImpact)
	api("GET /api/collections/{id}/usage", h.handleCollectionUsage)
	api("GET /api/row-sources/facets/{library}/{facet}", h.handleRowSourceFacets)
}

// pageTemplates gives a page's default rows (Reset to default).
type pageTemplates interface {
	TemplatePage(ctx context.Context, key core.PageKey) (core.RowPage, error)
}

// handlePageTemplate returns the page's default rows; the console puts them
// in the draft, so nothing changes until the owner saves.
func (h *Handler) handlePageTemplate(w http.ResponseWriter, r *http.Request) {
	e, ok := h.pagesEngine(w)
	if !ok {
		return
	}
	key, ok := pageKey(w, r)
	if !ok {
		return
	}
	tp, ok := e.(pageTemplates)
	if !ok {
		writeError(w, http.StatusNotImplemented, "no_template", "this server has no default rows for pages")
		return
	}
	p, err := tp.TemplatePage(r.Context(), key)
	if err != nil {
		writePageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// pagesEngine returns the engine, or writes 503 when there is none.
func (h *Handler) pagesEngine(w http.ResponseWriter) (RecommendationPages, bool) {
	e := h.deps.Personalization
	if e == nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "Recommendations are not available yet")
		return nil, false
	}
	return e, true
}

// pageKey reads and validates the {key} path value.
func pageKey(w http.ResponseWriter, r *http.Request) (core.PageKey, bool) {
	k := pageKeyFromPath(r.PathValue("key"))
	if !k.Valid() {
		writeError(w, http.StatusNotFound, "not_found", "no such page")
		return "", false
	}
	return k, true
}

// writePageError maps the engine's page errors onto the API.
func writePageError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, personalize.ErrPageConflict):
		writeError(w, http.StatusConflict, "conflict", "Someone else saved this page. Reload it to see their changes.")
	default:
		writeEngineError(w, err)
	}
}

// PageSummaries lists Home and every rows tab of every library, in
// library and tab order.
func PageSummaries(ctx context.Context, e RecommendationPages) ([]core.PageSummary, error) {
	home, err := e.PageDocument(ctx, core.PageHome)
	if err != nil {
		return nil, err
	}
	homeSummary := summary(home.Page, home.Saved, "Home", 0, "", "", []string{"vela", "plex", "mediaBrowser", "silo"})
	homeSummary.Catalogue = true
	out := []core.PageSummary{homeSummary}
	for _, l := range home.Libraries {
		catalogue := l.Plugin == "" && l.PluginID == "" && (slices.Contains(l.Caps, core.CapCatalogue) || l.MediaType != "")
		for i, t := range l.RowsTabs {
			key := core.LibraryPage(l.ID, t.Key)
			p, saved := e.Page(ctx, key)
			// The first rows tab is what Plex, Jellyfin, Emby and Silo
			// show as the library's Recommended page; the others are
			// Vela-only tabs.
			apps := []string{"vela"}
			if i == 0 {
				apps = append(apps, "silo")
				if l.MediaType != "" {
					apps = append(apps, "plex", "mediaBrowser")
				}
			}
			ps := summary(p, saved, l.Name+" › "+t.Label, l.ID, t.Key, l.Experience, apps)
			ps.MediaType = l.MediaType
			ps.PluginID = l.PluginID
			ps.Catalogue = catalogue
			out = append(out, ps)
		}
	}
	return out, nil
}

func summary(p core.RowPage, saved bool, name string, lib core.LibraryID, tab, experience string, apps []string) core.PageSummary {
	return core.PageSummary{Key: p.Key, Name: name, Library: lib, Tab: tab, Experience: experience,
		RowCount: len(p.Rows), Saved: saved, Apps: apps}
}

func (h *Handler) handleListPages(w http.ResponseWriter, r *http.Request) {
	e, ok := h.pagesEngine(w)
	if !ok {
		return
	}
	out, err := PageSummaries(r.Context(), e)
	if err != nil {
		writePageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) writePageDocument(w http.ResponseWriter, r *http.Request, e RecommendationPages, key core.PageKey) {
	h.writePageDocumentAt(w, r, e, key, nil)
}

func (h *Handler) writePageDocumentAt(w http.ResponseWriter, r *http.Request, e RecommendationPages, key core.PageKey, saved *core.RowPage) {
	doc, err := e.PageDocument(r.Context(), key)
	if err != nil {
		writePageError(w, err)
		return
	}
	if _, _, ok := key.Library(); ok && doc.Library == nil {
		writeError(w, http.StatusNotFound, "not_found", "no such library")
		return
	}
	if saved != nil {
		doc.Page, doc.Saved = *saved, true
	}
	h.nameViewerChanges(r.Context(), doc.ViewersWithChanges)
	w.Header().Set("ETag", strconv.FormatInt(doc.Page.Revision, 10))
	writeJSON(w, http.StatusOK, doc)
}

// nameViewerChanges fills viewer names (the engine knows only ids).
func (h *Handler) nameViewerChanges(ctx context.Context, vs []core.ViewerChanges) {
	if len(vs) == 0 {
		return
	}
	users, err := h.storedViewers(ctx)
	if err != nil {
		return
	}
	names := make(map[int64]string, len(users))
	for _, u := range users {
		names[u.ID] = u.Title
		if names[u.ID] == "" {
			names[u.ID] = u.Username
		}
	}
	for i := range vs {
		if vs[i].Name == "" {
			vs[i].Name = names[vs[i].ID]
		}
	}
}

func (h *Handler) handleGetPage(w http.ResponseWriter, r *http.Request) {
	e, ok := h.pagesEngine(w)
	if !ok {
		return
	}
	key, ok := pageKey(w, r)
	if !ok {
		return
	}
	h.writePageDocument(w, r, e, key)
}

// handlePutPage saves the whole page. If-Match carries the revision the
// page was loaded at (0 for a page never saved).
func (h *Handler) handlePutPage(w http.ResponseWriter, r *http.Request) {
	e, ok := h.pagesEngine(w)
	if !ok {
		return
	}
	key, ok := pageKey(w, r)
	if !ok {
		return
	}
	match := strings.Trim(strings.TrimPrefix(strings.TrimSpace(r.Header.Get("If-Match")), "W/"), `"`)
	rev, err := strconv.ParseInt(match, 10, 64)
	if err != nil || rev < 0 {
		writeError(w, http.StatusPreconditionRequired, "precondition_required", "If-Match must carry the page revision it was loaded at")
		return
	}
	var p core.RowPage
	if err := decodeJSON(r, &p); err != nil {
		writeValidationError(w, []FieldError{{Field: "page", Message: err.Error()}})
		return
	}
	p.Key, p.Revision = key, rev
	var saved core.RowPage
	if r.URL.Query().Has("variant") {
		viewer, parseErr := strconv.ParseInt(r.URL.Query().Get("variant"), 10, 64)
		if parseErr != nil || viewer < 0 {
			writeValidationError(w, []FieldError{{Field: "variant", Message: "Choose Everyone or a viewer"}})
			return
		}
		if scoped, ok := e.(interface {
			SavePageVariant(context.Context, core.RowPage, int64) (core.RowPage, error)
		}); ok {
			saved, err = scoped.SavePageVariant(r.Context(), p, viewer)
		} else {
			err = core.ErrNotAvailable
		}
	} else {
		saved, err = e.SavePage(r.Context(), p)
	}
	if err != nil {
		writePageError(w, err)
		return
	}
	setAuditNote(r, string(key), map[string]any{"viewerId": r.URL.Query().Get("variant")})
	h.writePageDocumentAt(w, r, e, key, &saved)
}

func (h *Handler) handleResetPage(w http.ResponseWriter, r *http.Request) {
	e, ok := h.pagesEngine(w)
	if !ok {
		return
	}
	key, ok := pageKey(w, r)
	if !ok {
		return
	}
	var err error
	if match := r.Header.Get("If-Match"); match != "" {
		rev, parseErr := strconv.ParseInt(match, 10, 64)
		scoped, supported := e.(interface {
			ResetPageAt(context.Context, core.PageKey, int64) error
		})
		if parseErr != nil || rev < 0 || !supported {
			writeError(w, http.StatusPreconditionFailed, "precondition_failed", "The page revision could not be checked.")
			return
		}
		err = scoped.ResetPageAt(r.Context(), key, rev)
	} else {
		err = e.ResetPage(r.Context(), key)
	}
	if err != nil {
		writePageError(w, err)
		return
	}
	setAuditNote(r, string(key), nil)
	h.writePageDocument(w, r, e, key)
}

func (h *Handler) handlePageSources(w http.ResponseWriter, r *http.Request) {
	e, ok := h.pagesEngine(w)
	if !ok {
		return
	}
	key, ok := pageKey(w, r)
	if !ok {
		return
	}
	out, err := e.PageSources(r.Context(), key)
	if err != nil {
		writePageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// previewViewer resolves a preview's viewer: nil for 0 (the typical viewer).
func (h *Handler) previewViewer(w http.ResponseWriter, r *http.Request, id int64) (*core.User, bool) {
	if id == 0 {
		return nil, true
	}
	users, err := h.storedViewers(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "users_failed", err.Error())
		return nil, false
	}
	for i := range users {
		if users[i].ID == id {
			return &users[i].User, true
		}
	}
	writeValidationError(w, []FieldError{{Field: "viewer", Message: "no such viewer"}})
	return nil, false
}

func (h *Handler) handlePagePreview(w http.ResponseWriter, r *http.Request) {
	e, ok := h.pagesEngine(w)
	if !ok {
		return
	}
	key, ok := pageKey(w, r)
	if !ok {
		return
	}
	var body core.PagePreviewRequest
	if err := decodeJSON(r, &body); err != nil {
		writeValidationError(w, []FieldError{{Field: "body", Message: err.Error()}})
		return
	}
	if body.Count < 0 || body.Count > 100 {
		writeValidationError(w, []FieldError{{Field: "count", Message: "must be 1-100"}})
		return
	}
	if body.Page != nil {
		body.Page.Key = key
	}
	viewer, ok := h.previewViewer(w, r, body.Viewer)
	if !ok {
		return
	}
	now := time.Now()
	if body.At.IsZero() {
		body.At = now
	}
	cacheKey, cacheable := pagePreviewKey(r.Context(), e, viewer, key, body, now)
	if cacheable {
		if data := h.pagePreviews.get(cacheKey); data != nil {
			writePagePreview(w, data)
			return
		}
	}
	out, err := e.PreviewPage(r.Context(), viewer, key, body)
	if err != nil {
		writePageError(w, err)
		return
	}
	response := map[string]any{
		"summary": out.Summary, "rows": previewRows(out.Rows),
		"access": out.Access, "generatedAt": out.GeneratedAt.UTC(),
		"context": map[string]any{"daypart": out.Context.Daypart, "weekend": out.Context.Weekend},
	}
	if out.PersonalPicksPendingFor != "" {
		// Picks are still being built; a cached copy would keep saying so.
		response["personalPicksPendingFor"] = out.PersonalPicksPendingFor
		cacheable = false
	}
	data, err := json.Marshal(response)
	if err != nil {
		writePageError(w, err)
		return
	}
	if cacheable {
		h.pagePreviews.put(cacheKey, data)
	}
	writePagePreview(w, data)
}

func (h *Handler) handlePageRowPreview(w http.ResponseWriter, r *http.Request) {
	e, ok := h.pagesEngine(w)
	if !ok {
		return
	}
	key, ok := pageKey(w, r)
	if !ok {
		return
	}
	var body core.RowPreviewRequest
	if err := decodeJSON(r, &body); err != nil {
		writeValidationError(w, []FieldError{{Field: "body", Message: err.Error()}})
		return
	}
	if body.Count < 0 || body.Count > 40 {
		writeValidationError(w, []FieldError{{Field: "count", Message: "must be 1-40"}})
		return
	}
	viewer, ok := h.previewViewer(w, r, body.Viewer)
	if !ok {
		return
	}
	out, err := e.PreviewPageRow(r.Context(), viewer, key, body)
	if err != nil {
		writePageError(w, err)
		return
	}
	response := map[string]any{"rows": previewRows(out.Rows), "total": out.Total}
	if out.CollectionPage != nil {
		response["collectionPage"] = map[string]any{"name": out.CollectionPage.Name, "rows": previewRows(out.CollectionPage.Rows)}
	}
	writeJSON(w, http.StatusOK, response)
}

// handlePageImpact takes {page} and answers "Affects N
// viewers · M have changes".
func (h *Handler) handlePageImpact(w http.ResponseWriter, r *http.Request) {
	e, ok := h.pagesEngine(w)
	if !ok {
		return
	}
	key, ok := pageKey(w, r)
	if !ok {
		return
	}
	var body core.PagePreviewRequest
	if err := decodeJSON(r, &body); err != nil {
		writeValidationError(w, []FieldError{{Field: "body", Message: err.Error()}})
		return
	}
	if body.Page == nil {
		writeValidationError(w, []FieldError{{Field: "page", Message: "the draft page is required"}})
		return
	}
	body.Page.Key = key
	out, err := e.PageImpact(r.Context(), key, *body.Page)
	if err != nil {
		writePageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCollectionUsage is Collection Studio's "Used on".
func (h *Handler) handleCollectionUsage(w http.ResponseWriter, r *http.Request) {
	e, ok := h.pagesEngine(w)
	if !ok {
		return
	}
	names := map[core.PageKey]string{}
	if sums, err := PageSummaries(r.Context(), e); err == nil {
		for _, s := range sums {
			names[s.Key] = s.Name
		}
	}
	uses := e.CollectionUsage(r.Context(), r.PathValue("id"), func(k core.PageKey) string {
		if n := names[k]; n != "" {
			return n
		}
		return "A page that no longer exists"
	})
	explicit := make([]core.PageUsage, 0, len(uses))
	pickedOn := []string{}
	for _, use := range uses {
		if use.PickedByEther {
			pickedOn = append(pickedOn, use.PageName)
		} else {
			explicit = append(explicit, use)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"uses": explicit, "pickedOn": pickedOn})
}

// handleRowSourceFacets lists a library's values of a facet for a row
// parameter picker: {"values": [FacetPick], "next": offset?, "pending"}.
// Values come from the catalogue's cached facet snapshot (never a count
// over the library on the request), filtered by ?q= and paged by
// ?offset=&limit= (limit ≤ 200, default 50).
func (h *Handler) handleRowSourceFacets(w http.ResponseWriter, r *http.Request) {
	e, ok := h.pagesEngine(w)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("library"), 10, 64)
	if err != nil || id < 1 {
		writeError(w, http.StatusNotFound, "not_found", "no such library")
		return
	}
	q := r.URL.Query()
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	// A library page's document names its library (in memory).
	doc, err := e.PageDocument(r.Context(), core.PageHome)
	if err != nil {
		writePageError(w, err)
		return
	}
	var lib *core.PageLibrary
	for i := range doc.Libraries {
		if doc.Libraries[i].ID == core.LibraryID(id) {
			lib = &doc.Libraries[i]
		}
	}
	if lib == nil {
		writeError(w, http.StatusNotFound, "not_found", "no such library")
		return
	}
	out := map[string]any{"values": []core.FacetPick{}}
	facets, _ := h.deps.CatalogHelper.(interface {
		ConsoleFacets(context.Context, core.MediaType, string) ([]core.FacetValue, bool, error)
	})
	// Only catalogue libraries have catalogue facets; plugin libraries'
	// declared facets are not offered as parameters yet.
	if lib.MediaType == "" || facets == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	vals, pending, err := facets.ConsoleFacets(r.Context(), lib.MediaType, r.PathValue("facet"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "no such facet")
		return
	}
	if r.PathValue("facet") == "genre" {
		// Ether's anime classification is a genre choice too.
		vals = append([]core.FacetValue{{Key: personalize.GenreAnime, Title: "Anime"}}, vals...)
	}
	needle := strings.ToLower(strings.TrimSpace(q.Get("q")))
	picks := make([]core.FacetPick, 0, limit)
	seen := 0
	for _, v := range vals {
		label := v.Title
		if label == "" {
			label = v.Key
		}
		if needle != "" && !strings.Contains(strings.ToLower(label), needle) && !strings.Contains(strings.ToLower(v.Key), needle) {
			continue
		}
		seen++
		if seen <= offset {
			continue
		}
		if len(picks) == limit {
			out["next"] = offset + limit
			break
		}
		picks = append(picks, core.FacetPick{Value: v.Key, Label: label, Count: v.Count})
	}
	out["values"] = picks
	if pending {
		out["pending"] = true
	}
	writeJSON(w, http.StatusOK, out)
}

// previewRow is a served row as the console draws it: titles as
// TitleCards with browser-loadable images.
type previewRow struct {
	HubID         string                `json:"hubId"`
	RowID         string                `json:"rowId,omitempty"`
	Library       core.LibraryID        `json:"library,omitempty"`
	Mode          string                `json:"mode,omitempty"`
	Why           string                `json:"why,omitempty"`
	KeptRepeats   int                   `json:"keptRepeats,omitempty"`
	Note          string                `json:"note,omitempty"`
	Look          core.RowLook          `json:"look"`
	Personal      bool                  `json:"personal"`
	Flags         []string              `json:"flags,omitempty"`
	Ghost         bool                  `json:"ghost,omitempty"`
	HiddenReason  string                `json:"hiddenReason,omitempty"`
	PreviewAs     int64                 `json:"previewAs,omitempty"`
	PreviewAt     *time.Time            `json:"previewAt,omitempty"`
	Present       core.RowPresentation  `json:"present"`
	Title         string                `json:"title"`
	Kind          string                `json:"kind"`
	Source        string                `json:"source"`
	Items         []homeTitleCard       `json:"items"`
	DuplicateOf   string                `json:"duplicateOf,omitempty"`
	EmptyReason   string                `json:"emptyReason,omitempty"`
	EmptyCount    int                   `json:"emptyCount,omitempty"`
	MinimumCount  int                   `json:"minimumCount,omitempty"`
	DisplayName   string                `json:"displayName,omitempty"`
	VariantLabel  string                `json:"variantLabel,omitempty"`
	SkippedTitles []previewSkippedTitle `json:"skippedTitles,omitempty"`
	ItemReasons   map[string]string     `json:"itemReasons,omitempty"`
}

type previewSkippedTitle struct {
	RatingKey       string `json:"ratingKey"`
	Title           string `json:"title"`
	Reason          string `json:"reason"`
	EarlierRowTitle string `json:"earlierRowTitle,omitempty"`
	EarlierRowHubID string `json:"earlierRowHubId,omitempty"`
}

func previewRows(rows []core.HomeRow) []previewRow {
	out := make([]previewRow, 0, len(rows))
	for _, row := range rows {
		pr := previewRow{HubID: row.HubID, RowID: row.RowID, Library: row.Library, Mode: row.Mode, Why: row.Why, Note: row.Note, KeptRepeats: row.KeptRepeats,
			Look: row.Look, Personal: row.Personal, Flags: row.Flags, Ghost: row.Ghost, Present: row.Present, Title: row.Title,
			HiddenReason: row.HiddenReason, DuplicateOf: row.DuplicateOf, EmptyReason: row.EmptyReason, EmptyCount: row.EmptyCount, MinimumCount: row.MinimumCount, PreviewAs: row.PreviewAs, PreviewAt: row.PreviewAt,
			DisplayName: row.DisplayName, VariantLabel: row.VariantLabel,
			Kind: row.Kind, Source: row.Source, Items: make([]homeTitleCard, 0, len(row.Items))}
		for _, t := range row.Items {
			if t.Type == core.TypeEpisode && t.StillPath != "" {
				t.BackdropPath = t.StillPath
			}
			pr.Items = append(pr.Items, homeCard(t))
		}
		for _, c := range row.Hub.Collections {
			poster := adminImageURL(c.PosterPath, 342)
			if c.PosterPath != "" && !validImagePath(c.PosterPath) {
				poster = "/ether/api/collections/" + strconv.FormatInt(c.Key.TMDB(), 10) + "/artwork?card=1&v=" + strconv.FormatInt(c.UpdatedAt.Unix(), 10)
			}
			backdrop := poster
			if validImagePath(c.BackdropPath) {
				backdrop = adminImageURL(c.BackdropPath, 780)
			}
			pr.Items = append(pr.Items, homeTitleCard{Key: c.Key.String(), Type: "collection", Title: c.Title,
				Summary: c.Summary, Poster: poster, Backdrop: backdrop,
				NetworkTile: c.Key.IsHomeNetwork() || c.BrandColor != "" || c.LogoIsWordmark})
		}
		for _, skipped := range row.SkippedTitles {
			pr.SkippedTitles = append(pr.SkippedTitles, previewSkippedTitle{
				RatingKey: skipped.RatingKey.String(), Title: skipped.Title, Reason: skipped.Reason,
				EarlierRowTitle: skipped.EarlierRowTitle, EarlierRowHubID: skipped.EarlierRowHubID,
			})
		}
		if len(row.ItemReasons) > 0 {
			pr.ItemReasons = make(map[string]string, len(row.ItemReasons))
			for k, v := range row.ItemReasons {
				pr.ItemReasons[k.String()] = v
			}
		}
		out = append(out, pr)
	}
	return out
}
