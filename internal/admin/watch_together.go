package admin

import (
	"context"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// WatchTogetherRoom is one open watch-together room as the viewer portal
// lists it. Like Jellyfin's SyncPlay list it names no title, code or invite.
type WatchTogetherRoom struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Members int    `json:"members"`
}

type watchTogetherReply struct {
	Available bool                `json:"available"`
	WebURL    string              `json:"webUrl,omitempty"`
	Rooms     []WatchTogetherRoom `json:"rooms"`
}

// WatchTogetherRooms lists the rooms visible to a viewer. It returns nil when
// browser watch together is unavailable and an empty list when no rooms are open.
type WatchTogetherRooms func(context.Context, *core.Viewer) []frontend.PartyView

// handleMeWatchTogether tells a viewer where to watch with others: the
// Jellyfin Web app Ether serves (its SyncPlay is the shared room Silo Watch
// Party joins too) and the rooms open now.
func (h *Handler) handleMeWatchTogether(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	viewer, err := h.portalViewer(r)
	if err != nil || viewer == nil {
		writeError(w, 401, "unauthorized", "sign in required")
		return
	}
	out := watchTogetherReply{Rooms: []WatchTogetherRoom{}}
	if h.deps.WatchTogether == nil || !h.frontendEnabled(r.Context(), "jellyfin") {
		writeJSON(w, 200, out)
		return
	}
	u, err := h.resolveAppAddress(r.Context(), r, "jellyfin", "/jellyfin", false)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		writeJSON(w, 200, out)
		return
	}
	rooms := h.deps.WatchTogether(r.Context(), viewer)
	if rooms == nil {
		writeJSON(w, 200, out)
		return
	}
	u.User = nil
	u.Path = strings.TrimRight(u.Path, "/") + "/web/"
	out.Available, out.WebURL = true, u.String()
	for _, view := range rooms {
		if view.Phase == "ended" {
			continue
		}
		state := view.Playback
		if state == "" {
			state = view.Phase
		}
		out.Rooms = append(out.Rooms, WatchTogetherRoom{Name: view.Name, State: state, Members: len(view.Members)})
	}
	writeJSON(w, 200, out)
}

// frontendEnabled reports whether the owner turned a protocol frontend on.
func (h *Handler) frontendEnabled(ctx context.Context, id string) bool {
	if h.deps.Frontends == nil {
		return false
	}
	infos, err := h.deps.Frontends.List(ctx)
	if err != nil {
		return false
	}
	for _, info := range infos {
		if string(info.Descriptor.ID) == id {
			return info.Enabled
		}
	}
	return false
}
