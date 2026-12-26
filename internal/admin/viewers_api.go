package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
)

// ViewerCatalogRules stores catalogue preferences independently of content safety.
type ViewerCatalogRules interface {
	RefreshViewerRules(context.Context) error
	ViewerRules(int64) catalog.ViewerRules
	PutViewerRules(context.Context, int64, catalog.ViewerRules) error
	LibraryPolicies() catalog.LibraryPolicies
}

// Personalization is the engine behind the viewers, Recommendations pages
// and insights endpoints. Implemented by internal/personalize.Engine.
type Personalization interface {
	RecommendationPages
	ViewerStats(ctx context.Context, userIDs []int64) (map[int64]core.ViewerStats, error)
	RecentActivity(ctx context.Context, userID int64, limit int) ([]core.ViewerActivity, error)
	Taste(ctx context.Context, user *core.User) (*core.TasteProfile, error)
	SetTasteOverrides(ctx context.Context, user *core.User, overrides []core.TasteOverride) (*core.TasteProfile, error)
	Refresh(ctx context.Context, user *core.User) error
	RowInsights(ctx context.Context, days int) ([]core.RowInsight, error)
	RecommendationReport(context.Context, int, int64) (core.RecommendationReport, error)
	RecommendationDetail(context.Context, int, string, int64) (core.RecommendationDetail, error)
	// RankerInsight describes the learned ranking model.
	RankerInsight(ctx context.Context) (core.RankerInsight, error)
	Activity(ctx context.Context, days int) ([]core.ActivityDay, error)
}

// invalidFields is implemented by Personalization validation errors.
type invalidFields interface {
	error
	InvalidFields() [][2]string
}

// personalizationRoutes registers the viewers, Recommendations pages and insights API.
func (h *Handler) personalizationRoutes(api func(pattern string, fn http.HandlerFunc)) {
	api("GET /api/viewers/sign-in-providers", h.handleSignInProviders)
	api("PUT /api/viewers/sign-in-providers", h.handleSignInProviders)
	api("GET /api/viewers/{id}/directory-account", h.handleDirectoryLink)
	api("POST /api/viewers/{id}/directory-account/search", h.handleDirectoryLink)
	api("PUT /api/viewers/{id}/directory-account", h.handleDirectoryLink)
	api("DELETE /api/viewers/{id}/directory-account", h.handleDirectoryLink)
	api("GET /api/viewers", h.handleViewers)
	api("GET /api/viewers/{id}/catalog-rules", h.handleViewerCatalogRules)
	api("PUT /api/viewers/{id}/catalog-rules", h.handleViewerCatalogRules)
	api("GET /api/viewers/{id}", h.handleViewer)
	api("GET /api/viewers/{id}/recommendation-languages", h.handleViewerRecommendationLanguages)
	api("PUT /api/viewers/{id}/recommendation-languages", h.handleViewerRecommendationLanguages)
	api("GET /api/viewers/{id}/taste", h.handleViewerTaste)
	api("PUT /api/viewers/{id}/taste/overrides", h.handleViewerOverrides)
	api("POST /api/viewers/{id}/refresh", h.handleViewerRefresh)
	api("POST /api/viewers/{id}/trakt", h.handleTraktStatus)
	api("PUT /api/viewers/{id}/trakt/direction", h.handleTraktDirection)
	api("POST /api/viewers/{id}/trakt/check", h.handleTraktCheck)
	api("GET /api/viewers/{id}/trakt/unmatched", h.handleTraktUnmatched)
	api("POST /api/viewers/{id}/trakt/device", h.handleTraktStart)
	api("POST /api/viewers/{id}/trakt/poll", h.handleTraktPoll)
	api("POST /api/viewers/{id}/trakt/disconnect", h.handleTraktDisconnect)
	h.pageRoutes(api)
	api("GET /api/insights/rows", h.handleInsightRows)
	api("GET /api/insights/recommendations", h.handleRecommendationReport)
	api("GET /api/insights/recommendations/row", h.handleRecommendationDetail)
	api("GET /api/insights/ranker", h.handleInsightRanker)
	api("GET /api/insights/activity", h.handleInsightActivity)

	api("GET /api/viewers/{id}/plex-watch", h.handlePlexWatchStatus)
	api("POST /api/viewers/{id}/plex-watch/pin", h.handlePlexWatchPIN)
	api("POST /api/viewers/{id}/plex-watch/pin/finish", h.handlePlexWatchPINFinish)
	api("PUT /api/viewers/{id}/plex-watch", h.handlePlexWatchEnabled)
	api("POST /api/viewers/{id}/plex-watch/disconnect", h.handlePlexWatchDisconnect)
	api("POST /api/viewers/{id}/plex-watch/retry", h.handlePlexWatchRetry)
	api("POST /api/viewers/{id}/plex-watch/export", h.handlePlexWatchExport)
	api("POST /api/viewers/{id}/plex-watch/import", h.handlePlexWatchImport)
}

// writeEngineError maps engine errors onto the API's error shapes.
func writeEngineError(w http.ResponseWriter, err error) {
	var inv invalidFields
	switch {
	case errors.As(err, &inv):
		var fields []FieldError
		for _, f := range inv.InvalidFields() {
			fields = append(fields, FieldError{Field: f[0], Message: f[1]})
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{"code": "validation", "message": inv.Error(), "fields": fields},
		})
	case errors.Is(err, core.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "timeout", "the personalization engine did not answer in time")
	default:
		writeError(w, http.StatusInternalServerError, "personalization_failed", err.Error())
	}
}

// ViewerRecord is a stored identity plus read-only Plex membership metadata.
// Imported history does not grant server access.
type ViewerRecord struct {
	core.User
	Active bool
	Origin string
	// Home is a Plex Home (managed) user. OwnerEnabled is false when the
	// owner paused the viewer. PlexShared is whether plex.tv still
	// shares the server with them. HasPlex is whether they carry a Plex
	// account id.
	Home         bool
	OwnerEnabled bool
	PlexShared   bool
	HasPlex      bool
}

func (u ViewerRecord) accessStatus() string {
	if u.IsOwner {
		return "owner"
	}
	if u.Active {
		return "active"
	}
	if u.Origin == "imported" {
		return "imported"
	}
	return "inactive"
}

// viewer is the Viewer shape of the contract.
type viewer struct {
	ID              int64           `json:"id"`
	PlexID          int64           `json:"plexId"`
	Username        string          `json:"username"`
	Title           string          `json:"title"`
	Thumb           string          `json:"thumb,omitempty"`
	IsOwner         bool            `json:"isOwner"`
	AccessStatus    string          `json:"accessStatus"`
	LastActive      *time.Time      `json:"lastActive,omitempty"`
	Plays30d        int             `json:"plays30d"`
	HoursWatched30d float64         `json:"hoursWatched30d"`
	Lifecycle       viewerLifecycle `json:"lifecycle"`
	// AgeLimit is the viewer's content-rating ceiling ("" none).
	AgeLimit   string `json:"ageLimit,omitempty"`
	KidProfile bool   `json:"kidProfile,omitempty"`
}

func toViewer(u ViewerRecord, st core.ViewerStats) viewer {
	v := viewer{ID: u.ID, PlexID: u.PlexID, Username: u.Username, Title: u.Title, Thumb: u.Thumb, IsOwner: u.IsOwner,
		AccessStatus: u.accessStatus(), Plays30d: st.Plays30d, HoursWatched30d: st.HoursWatched30d, Lifecycle: lifecycleOf(u),
		AgeLimit: u.MaxContentRating}
	if v.Title == "" {
		v.Title = u.Username
	}
	if !st.LastActive.IsZero() {
		t := st.LastActive.UTC()
		v.LastActive = &t
	}
	return v
}

func (h *Handler) viewerSummary(u ViewerRecord, stats core.ViewerStats) viewer {
	row := toViewer(u, stats)
	if h.deps.IsKidProfile != nil && !u.IsOwner {
		row.KidProfile = h.deps.IsKidProfile(u.ID)
	}
	return row
}

// viewerByID looks a user up for a {id} path parameter, answering 400/404
// itself when it cannot.
func (h *Handler) viewerByID(w http.ResponseWriter, r *http.Request) (*ViewerRecord, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "viewer id must be a number")
		return nil, false
	}
	return h.recordByID(w, r, id)
}

func (h *Handler) handleViewers(w http.ResponseWriter, r *http.Request) {
	users, err := h.storedViewers(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "users_failed", err.Error())
		return
	}
	ids := make([]int64, len(users))
	for i, u := range users {
		ids[i] = u.ID
	}
	stats, err := h.deps.Personalization.ViewerStats(r.Context(), ids)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	out := make([]viewer, 0, len(users))
	for _, u := range users {
		out = append(out, h.viewerSummary(u, stats[u.ID]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"viewers": out})
}

type recentViewing struct {
	Title     homeTitleCard `json:"title"`
	At        time.Time     `json:"at"`
	Completed bool          `json:"completed"`
	Progress  float64       `json:"progress"`
}

func (h *Handler) handleViewer(w http.ResponseWriter, r *http.Request) {
	u, ok := h.viewerByID(w, r)
	if !ok {
		return
	}
	stats, err := h.deps.Personalization.ViewerStats(r.Context(), []int64{u.ID})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	recent, err := h.deps.Personalization.RecentActivity(r.Context(), u.ID, 30)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	rv := make([]recentViewing, 0, len(recent))
	for _, a := range recent {
		rv = append(rv, recentViewing{Title: homeCard(a.Title), At: a.At.UTC(), Completed: a.Completed, Progress: a.Progress})
	}
	var pinSet *bool
	var defaultSkin *string
	if h.profileConsoleOwner(r) && u.Origin != "dlna_guest" {
		if _, ok := h.deps.Users.(viewerSkinSettings); ok {
			defaultSkin = &u.DefaultVelaSkinID
		}
	}
	if h.profileConsoleOwner(r) && h.deps.IdentityGrants != nil && u.Origin != "dlna_guest" {
		if set, err := h.deps.IdentityGrants.ProfilePINSet(r.Context(), u.ID); err == nil {
			pinSet = &set
		}
	}
	writeJSON(w, http.StatusOK, struct {
		viewer
		Recent             []recentViewing `json:"recent"`
		ProfilePINRequired *bool           `json:"profilePinRequired,omitempty"`
		DefaultVelaSkinID  *string         `json:"defaultVelaSkinId,omitempty"`
	}{h.viewerSummary(*u, stats[u.ID]), rv, pinSet, defaultSkin})
}

type viewerRecommendationLanguages interface {
	PreferredLanguages(context.Context, int64) ([]string, error)
	SetPreferredLanguages(context.Context, *core.User, []string) ([]string, error)
}

func (h *Handler) handleViewerRecommendationLanguages(w http.ResponseWriter, r *http.Request) {
	u, ok := h.viewerByID(w, r)
	if !ok {
		return
	}
	service, ok := h.deps.Personalization.(viewerRecommendationLanguages)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Recommendation preferences are unavailable")
		return
	}
	var body struct {
		Languages []string `json:"languages"`
	}
	var err error
	if r.Method == http.MethodPut {
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		lock := &h.viewerCuration[u.ID%int64(len(h.viewerCuration))]
		lock.Lock()
		defer lock.Unlock()
		if !matchViewerSettings(w, r, func() ([]string, error) {
			return service.PreferredLanguages(r.Context(), u.ID)
		}) {
			return
		}
		body.Languages, err = service.SetPreferredLanguages(r.Context(), &u.User, body.Languages)
	} else {
		body.Languages, err = service.PreferredLanguages(r.Context(), u.ID)
	}
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

func (h *Handler) handleViewerTaste(w http.ResponseWriter, r *http.Request) {
	u, ok := h.viewerByID(w, r)
	if !ok {
		return
	}
	p, err := h.deps.Personalization.Taste(r.Context(), &u.User)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) handleViewerOverrides(w http.ResponseWriter, r *http.Request) {
	u, ok := h.viewerByID(w, r)
	if !ok {
		return
	}
	var body struct {
		Overrides []core.TasteOverride `json:"overrides"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	if body.Overrides == nil {
		body.Overrides = []core.TasteOverride{}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	lock := &h.viewerCuration[u.ID%int64(len(h.viewerCuration))]
	lock.Lock()
	defer lock.Unlock()
	if !matchViewerSettings(w, r, func() ([]core.TasteOverride, error) {
		taste, err := h.deps.Personalization.Taste(ctx, &u.User)
		if taste == nil || err != nil {
			return nil, err
		}
		return taste.Overrides, nil
	}) {
		return
	}
	p, err := h.deps.Personalization.SetTasteOverrides(ctx, &u.User, body.Overrides)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) handleViewerRefresh(w http.ResponseWriter, r *http.Request) {
	u, ok := h.viewerByID(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	if err := h.deps.Personalization.Refresh(ctx, &u.User); err != nil {
		writeEngineError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- TitleCard -----------------------------------------------------------

// homeTitleCard is the TitleCard shape of the contract.
type homeTitleCard struct {
	Key            string   `json:"key"`
	Type           string   `json:"type"`
	Title          string   `json:"title"`
	Year           int      `json:"year,omitempty"`
	Summary        string   `json:"summary,omitempty"`
	Poster         string   `json:"poster,omitempty"`
	Backdrop       string   `json:"backdrop,omitempty"`
	NetworkTile    bool     `json:"networkTile,omitempty"`
	Rating         float64  `json:"rating,omitempty"`
	ContentRating  string   `json:"contentRating,omitempty"`
	RuntimeMinutes int      `json:"runtimeMinutes,omitempty"`
	Genres         []string `json:"genres,omitempty"`
	ShowTitle      string   `json:"showTitle,omitempty"`
	Season         int      `json:"season,omitempty"`
	Episode        int      `json:"episode,omitempty"`
}

// adminImageURL is a browser-loadable URL for a TMDB image path, served
// by the admin image proxy.
func adminImageURL(path string, width int) string {
	if path == "" {
		return ""
	}
	return "/ether/api/image?path=" + url.QueryEscape(path) + "&w=" + strconv.Itoa(width)
}

func homeCard(t core.Title) homeTitleCard {
	c := homeTitleCard{
		Key: t.Key.String(), Type: string(t.Type), Title: t.Title, Year: t.Year, Summary: t.Summary,
		Poster: adminImageURL(t.PosterPath, 342), Backdrop: adminImageURL(t.BackdropPath, 780),
		Rating: t.Rating, ContentRating: t.ContentRating, RuntimeMinutes: int(t.Runtime.Minutes()),
		Genres: t.Genres, ShowTitle: t.ShowTitle, Season: t.Season, Episode: t.Episode,
	}
	if t.Type == "live" && strings.HasPrefix(t.PosterPath, "/ether/api/livetv/channels/") {
		c.Poster, c.Backdrop = t.PosterPath, t.PosterPath
	}
	if c.Backdrop == "" && t.StillPath != "" {
		c.Backdrop = adminImageURL(t.StillPath, 780)
	}
	if c.Poster == "" {
		c.Poster = GeneratedPosterURL(&t, 342)
	}
	return c
}

// viewerDirectory is owner-facing identity/history browsing, not membership.
func (h *Handler) viewerDirectory(ctx context.Context) ([]core.User, error) {
	stored, err := h.storedViewers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]core.User, 0, len(stored))
	for _, u := range stored {
		out = append(out, u.User)
	}
	return out, nil
}

func (h *Handler) storedViewers(ctx context.Context) ([]ViewerRecord, error) {
	if h.deps.ViewerDirectory != nil {
		return h.deps.ViewerDirectory(ctx)
	}
	if h.deps.Users == nil {
		return nil, nil
	}
	users, err := h.deps.Users.Users(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ViewerRecord, 0, len(users))
	for _, u := range users {
		out = append(out, ViewerRecord{User: u, Active: true, OwnerEnabled: true, HasPlex: u.PlexID != 0, PlexShared: u.PlexID != 0 && !u.IsOwner})
	}
	return out, nil
}

func (h *Handler) handleViewerCatalogRules(w http.ResponseWriter, r *http.Request) {
	u, ok := h.viewerByID(w, r)
	if !ok {
		return
	}
	service := h.deps.ViewerCatalogRules
	if service == nil {
		writeError(w, 503, "unavailable", "Catalogue rules unavailable")
		return
	}
	if r.Method == http.MethodPut {
		var p catalog.ViewerRules
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		d.DisallowUnknownFields()
		if err := d.Decode(&p); err != nil {
			writeError(w, 400, "invalid", "Invalid catalogue rules")
			return
		}
		lock := &h.viewerCuration[u.ID%int64(len(h.viewerCuration))]
		lock.Lock()
		defer lock.Unlock()
		if !matchViewerSettings(w, r, func() (catalog.ViewerRules, error) {
			return service.ViewerRules(u.ID), nil
		}) {
			return
		}
		if err := service.PutViewerRules(r.Context(), u.ID, p); err != nil {
			writeError(w, 400, "invalid", err.Error())
			return
		}
		setAuditNote(r, strconv.FormatInt(u.ID, 10), map[string]any{"mode": p.Mode})
	}
	combined, ids, globalDefault := GlobalViewerCatalogRules(service)
	vr := service.ViewerRules(u.ID)
	if len(vr.Exemptions) > 0 {
		skip := map[string]bool{}
		for _, id := range vr.Exemptions {
			skip[id] = true
		}
		norm := make([]string, 0, len(vr.Exemptions))
		seen := map[string]bool{}
		for i, rule := range combined {
			if catalog.IsRuleExempt(skip, rule) && !seen[ids[i]] {
				seen[ids[i]] = true
				norm = append(norm, ids[i])
			}
		}
		for _, id := range vr.Exemptions {
			if !seen[id] {
				seen[id] = true
				norm = append(norm, id)
			}
		}
		vr.Exemptions = norm
	}
	writeJSON(w, 200, map[string]any{"policy": vr, "globalRules": combined, "globalDefault": globalDefault, "globalIDs": ids})
}

// GlobalViewerCatalogRules lists the catalogue rules that viewers may be
// exempted from, in the same order and with the same IDs as the console.
func GlobalViewerCatalogRules(service ViewerCatalogRules) ([]core.LibraryExclusion, []string, string) {
	pol := service.LibraryPolicies()
	movieRules := core.WithoutLibraryScopedRules(pol.MovieRules)
	showRules := core.WithoutLibraryScopedRules(pol.ShowRules)
	combined := make([]core.LibraryExclusion, 0, len(movieRules)+len(showRules))
	combined = append(combined, movieRules...)
	combined = append(combined, showRules...)
	ids := make([]string, len(combined))
	for i, rule := range combined {
		ids[i] = catalog.RuleIdentity(rule)
	}
	globalDefault := "show"
	if pol.MovieDefault == "hide" && pol.ShowDefault == "hide" {
		globalDefault = "hide"
	}
	return combined, ids, globalDefault
}

// matchViewerSettings checks an optional fingerprint while competing console
// writes for the same viewer are excluded.
func matchViewerSettings[T any](w http.ResponseWriter, r *http.Request, read func() (T, error)) bool {
	match := r.Header.Get("If-Match")
	if match == "" {
		return true
	}
	current, err := read()
	if err != nil {
		writeEngineError(w, err)
		return false
	}
	raw, err := json.Marshal(current)
	if err != nil {
		writeEngineError(w, err)
		return false
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != match {
		writeError(w, http.StatusPreconditionFailed, "precondition_failed", "These settings have changed. Review the current settings before trying again.")
		return false
	}
	return true
}
