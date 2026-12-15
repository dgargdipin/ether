package admin

import "net/http"

// SeasonPrefs is what a viewer switched off: every seasonal theme, or the
// listed occasions (keys "pluginId/occasionId").
type SeasonPrefs struct {
	AllOff bool     `json:"allOff"`
	Off    []string `json:"off"`
}

// handleSeason is GET /api/season: the occasion the console shows the signed-in
// owner (or server-wide occasions only for delegated administrators).
func (h *Handler) handleSeason(w http.ResponseWriter, r *http.Request) {
	var season any
	if h.deps.Season != nil {
		var viewerID int64
		access, _ := RequestAccess(r.Context())
		if !access.Admins {
			if access.Owner && access.OwnerID > 0 {
				viewerID = access.OwnerID
			} else if h.deps.Users != nil {
				if users, err := h.deps.Users.Users(r.Context()); err == nil {
					for _, u := range users {
						if u.IsOwner {
							viewerID = u.ID
							break
						}
					}
				}
			}
		}
		season = h.deps.Season(r.Context(), viewerID, "console")
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"season": season})
}

// handleMeSeason is GET /api/me/season: the occasion /ether/me shows the
// signed-in viewer.
func (h *Handler) handleMeSeason(w http.ResponseWriter, r *http.Request) {
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	var season any
	if h.deps.Season != nil {
		season = h.deps.Season(r.Context(), u.ID, "portal")
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"season": season})
}

// handleMeSeasonPrefs is GET and PUT /api/me/season/prefs: the viewer's own
// seasonal theme choice on /ether/me. PUT answers with the occasion the
// portal shows now, so the page can redraw at once.
func (h *Handler) handleMeSeasonPrefs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut && !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	if h.deps.SeasonPrefs == nil || h.deps.SaveSeasonPrefs == nil {
		writeError(w, http.StatusNotFound, "not_found", "Seasonal themes are unavailable.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodPut {
		var body SeasonPrefs
		if err := decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid", "invalid request")
			return
		}
		if _, err := h.deps.SaveSeasonPrefs(r.Context(), u.ID, body); err != nil {
			writeError(w, http.StatusInternalServerError, "season_prefs", "Your theme choice couldn't be saved.")
			return
		}
	}
	prefs, choices, err := h.deps.SeasonPrefs(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "season_prefs", "Your theme choice couldn't be read.")
		return
	}
	var season any
	if h.deps.Season != nil {
		season = h.deps.Season(r.Context(), u.ID, "portal")
	}
	writeJSON(w, http.StatusOK, map[string]any{"allOff": prefs.AllOff, "off": prefs.Off, "choices": choices, "season": season})
}
